package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"nudgebee/services/common"
	"nudgebee/services/query"
	"reflect"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"
	"github.com/samber/lo"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// StatusClientClosedRequest is the non-standard 499 (nginx's "client closed
// request") a table query answers with when its caller left before the answer was
// ready. It keeps abandoned requests out of the 400 count and out of the Warn
// access log, which cmd/main.go skips for this status.
const StatusClientClosedRequest = 499

func generateColumnFromAstField(f *ast.Field) query.QueryColumn {
	expr := ""
	args := []string{}
	if len(f.Arguments) > 0 {
		for _, arg := range f.Arguments {
			expr = arg.Name.Value
			// Argument values are usually string literals, but a non-string
			// literal (bool/list/object) makes GetValue() return a non-string
			// and an unchecked assertion would panic. Stringify defensively.
			if s, ok := arg.Value.GetValue().(string); ok {
				args = append(args, s)
			} else {
				args = append(args, fmt.Sprintf("%v", arg.Value.GetValue()))
			}
		}
	}
	return query.QueryColumn{Name: f.Name.Value, Expr: expr, Args: args}
}

func parseSelectColumns(actionPayload *ActionRequest) ([]query.QueryColumn, error) {
	var cols []query.QueryColumn
	gqlQuery := actionPayload.RequestQuery
	if gqlQuery == "" {
		return cols, nil
	}

	//parse the query to get the o/p fields
	parsedQuery, err := parser.Parse(parser.ParseParams{
		Source: &source.Source{
			Body: []byte(gqlQuery),
			Name: "GraphQL",
		},
	})
	if err != nil {
		return cols, err
	}
	//get the selection set
	actionNameToParser := actionPayload.Action.Name
	// for now only check first definition
	if len(parsedQuery.Definitions) == 0 {
		return cols, fmt.Errorf("graphql query has no definitions")
	}
	opDef, ok := parsedQuery.Definitions[0].(*ast.OperationDefinition)
	if !ok {
		return cols, fmt.Errorf("first graphql definition is not an operation")
	}
	if opDef.SelectionSet == nil || len(opDef.SelectionSet.Selections) == 0 {
		return cols, fmt.Errorf("graphql operation has no selections")
	}
	selectionSet := opDef.SelectionSet.Selections
	//get the selection set fields
	selectionSetIndex := -1
	for i, selection := range selectionSet {
		field, ok := selection.(*ast.Field)
		if !ok {
			// skip non-field selections (inline fragments, fragment spreads)
			continue
		}
		if field.Name.Value == actionNameToParser {
			selectionSetIndex = i
			break
		}
	}
	// When the action name isn't found, fall back to the first selection only for
	// single-selection queries (callers that don't set Action.Name). With multiple
	// selections a missing match is ambiguous, so error rather than silently
	// projecting the wrong field's columns.
	if selectionSetIndex == -1 {
		if len(selectionSet) == 1 {
			selectionSetIndex = 0
		} else {
			return cols, fmt.Errorf("action %q not found in graphql query selections", actionNameToParser)
		}
	}
	rootField, ok := selectionSet[selectionSetIndex].(*ast.Field)
	if !ok {
		return cols, fmt.Errorf("graphql selection is not a field")
	}
	if rootField.SelectionSet == nil {
		// no sub-selections to project
		return cols, nil
	}
	fields := rootField.SelectionSet.Selections
	// In the { rows { ... } } shape the columns are the rows' fields; anything
	// beside rows (has_more, execution_time) is the response's own, never a column.
	for _, field := range fields {
		if f, ok := field.(*ast.Field); ok && f.Name.Value == "rows" && f.SelectionSet != nil {
			fields = []ast.Selection{f}
			break
		}
	}

	for _, field := range fields {
		if f, ok := field.(*ast.Field); ok {
			if f.SelectionSet != nil {
				//get the nested fields
				nestedFields := f.SelectionSet.Selections
				for _, nestedField := range nestedFields {
					if nf, ok := nestedField.(*ast.Field); ok {
						cols = append(cols, generateColumnFromAstField(nf))
					}
				}
			} else {
				cols = append(cols, generateColumnFromAstField(f))
			}
		}
	}
	return cols, nil
}

func fixWhereClause(whereMap map[string]any) (map[string]any, error) {
	whereMap2 := make(map[string]any)
	binaryMap := make(map[string]any)
	for k, v := range whereMap {
		if k == "_and" || k == "_or" || k == "_not" {
			compositeClause := []any{}
			if reflect.TypeOf(v).Kind() == reflect.Slice {
				for _, subClause := range v.([]any) {
					w, err := fixWhereClause(subClause.(map[string]any))
					if err != nil {
						return nil, err
					}
					compositeClause = append(compositeClause, w)
				}
				whereMap2[k] = compositeClause
			} else {
				return nil, fmt.Errorf("invalid type for %s", k)
			}
		} else {
			binaryMap[k] = v
		}
	}
	whereMap2["_binary"] = binaryMap
	return whereMap2, nil
}

func handleQueryAction(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	t0 := time.Now()
	queryMap := actionPayload.Input
	if queryMap["where"] != nil {
		whereMap := queryMap["where"].(map[string]any)
		w, err := fixWhereClause(whereMap)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("unable to parse where clause - "+err.Error()))
			return
		}
		queryMap["where"] = w
	}
	if queryMap["having"] != nil {
		havingMap := queryMap["having"].(map[string]any)
		h, err := fixWhereClause(havingMap)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("unable to parse having clause - "+err.Error()))
			return
		}
		queryMap["having"] = h
	}
	if queryMap["columns"] == nil || len(queryMap["columns"].([]any)) == 0 {
		colsFromGql, err := parseSelectColumns(actionPayload)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("unable to parse graphql - "+err.Error()))
			return
		}

		queryMap["columns"] = colsFromGql
	} else if queryMap["columns"] != nil {
		cols := queryMap["columns"].([]any)
		queryMap["columns"] = lo.Map(cols, func(item any, index int) query.QueryColumn { return query.QueryColumn{Name: item.(string)} })
	}
	if queryMap["column_transformations"] != nil {
		transformations := queryMap["column_transformations"].([]any)
		for _, transformation := range transformations {
			transformationMap := transformation.(map[string]any)
			if transformationMap["name"] == nil || transformationMap["expr"] == nil {
				c.JSON(400, common.ErrorActionBadRequest("missing name/expr in column transformation"))
				return
			}
			name := transformationMap["name"].(string)
			expr := transformationMap["expr"].(string)
			args := []string{}

			if transformationMap["args"] != nil {
				for _, arg := range transformationMap["args"].([]any) {
					args = append(args, arg.(string))
				}
			}

			for i, col := range queryMap["columns"].([]query.QueryColumn) {
				if col.Name == name {
					col.Expr = expr
					col.Args = args
					queryMap["columns"].([]query.QueryColumn)[i] = col
					break
				}
			}

		}
	}

	var queryRequest query.QueryRequest
	err := common.UnmarshalMapToStruct(queryMap, &queryRequest)
	if err != nil {
		RespondError(c, err)
		return
	}
	if err := query.ValidatePageBounds(queryRequest); err != nil {
		c.JSON(400, common.ErrorActionBadRequest(err.Error()))
		return
	}
	// The byte budget is an argument, not part of the decoded request, so nothing
	// in the request body can choose its own.
	maxResponseBytes := query.MaxResponseBytes()

	queryRequest.Table = actionPayload.Action.Name
	q, _ := common.MarshalJson(queryRequest)
	logger.Info(fmt.Sprintf("Executing Query %v", string(q)))
	q, _ = common.MarshalJson(queryMap)
	logger.Info(fmt.Sprintf("Executing QueryMap %v", string(q)))
	ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)

	if err != nil {
		RespondError(c, err)
		return
	}
	parseTime := time.Since(t0)
	tExec := time.Now()
	resp, err := query.ExecuteQueryWithBudget(ctx, queryRequest, maxResponseBytes)
	execTime := time.Since(tExec)
	totalTime := time.Since(t0)

	cancelled := errors.Is(err, query.ErrQueryCancelled)
	timing := []any{
		"table", queryRequest.Table,
		"parse_ms", parseTime.Milliseconds(),
		"exec_ms", execTime.Milliseconds(),
		"total_ms", totalTime.Milliseconds(),
	}
	if cancelled {
		timing = append(timing, "cancelled", true)
	}
	ctx.GetLogger().Info("query execution time", timing...)

	if cancelled {
		// The caller is gone, so nobody reads this. The status is for our own
		// logs and dashboards: an abandoned request must not count as a bad one.
		c.JSON(StatusClientClosedRequest, common.ErrorActionBadRequest("client closed the request"))
		return
	}

	if errors.Is(err, query.ErrResponseTooLarge) {
		c.JSON(http.StatusRequestEntityTooLarge, common.ErrorActionBadRequest(query.ResponseTooLargeMessage(maxResponseBytes)))
		return
	}

	if err != nil {
		RespondError(c, err)
		return
	}

	if len(resp.Errors) > 0 {
		requestId := c.GetHeader("X-Request-ID")
		if requestId == "" {
			requestId = ctx.GetTraceId()
		}
		message, internal := queryErrorsMessage(resp.Errors, requestId)
		if internal {
			ctx.GetLogger().Error("query failed", "table", queryRequest.Table, "request_id", requestId, "errors", fmt.Sprintf("%v", resp.Errors))
			c.JSON(500, common.ErrorActionInternal(message))
			return
		}
		c.JSON(400, common.ErrorActionBadRequest(message))
		return
	}

	c.JSON(200, resp)
}

// queryErrorsMessage is the message a client gets for a failed query. Errors the
// engine raised for the request itself (4xx: unknown table, Access Denied) keep
// their text. A server-side error (5xx) can carry database or driver text,
// including values read by the query, so the client gets a generic message and
// the request id instead; the caller logs the detail. internal reports which.
func queryErrorsMessage(errs []common.Error, requestId string) (message string, internal bool) {
	for _, e := range errs {
		if e.Code >= 500 {
			if requestId == "" {
				return "Unable to execute query", true
			}
			return fmt.Sprintf("Unable to execute query (request id: %s)", requestId), true
		}
	}
	return fmt.Sprintf("query execution errors: %v", errs), false
}
