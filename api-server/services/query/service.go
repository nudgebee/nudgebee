package query

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"slices"
	"time"

	"github.com/samber/lo"
)

// ExecuteQuery runs a table query with no response byte budget. Internal Go
// callers use it; the RPC entries use ExecuteQueryWithBudget.
func ExecuteQuery(context *security.RequestContext, query QueryRequest) (QueryResponse, error) {
	return ExecuteQueryWithBudget(context, query, 0)
}

// ExecuteQueryWithBudget runs a table query and refuses it with
// ErrResponseTooLarge once its rows come to more than maxResponseBytes (0 means
// no budget; see MaxResponseBytes). The budget is an argument rather than a
// QueryRequest field so that decoding a request body can never set it.
func ExecuteQueryWithBudget(context *security.RequestContext, query QueryRequest, maxResponseBytes int) (QueryResponse, error) {
	startTime := time.Now()
	var sourceType database.DatabaseManagerType
	var tableDef TableDefinition
	queryArgs := []any{}
	var requestedAccountId string
	// Server-built account restriction for tables that define AccountScope.
	var accountScope string

	if tableDef1, ok := GetTableMetadata(query.Table); ok {
		sourceType = tableDef1.Source
		tableDef = tableDef1
	} else {
		return QueryResponse{
			Errors: []common.Error{
				common.ErrorBadRequest(fmt.Sprintf("table %s not found", query.Table)),
			},
			ExecutionTimeMs: time.Since(startTime).Milliseconds(),
		}, nil
	}

	if tableDef.Source == database.AgentMetrices {
		return processAgentMetrices(query, context, startTime, tableDef.PermissionModule)
	}

	if tableDef.SourceGenerator != nil {
		binary := query.Where.Binary
		accountIdColumnName := tableDef.AccountIdColumnName
		if binary != nil && binary[accountIdColumnName] != nil && binary[accountIdColumnName][Eq] != nil {
			account_id := binary[accountIdColumnName][Eq]
			accountIdStr, isString := account_id.(string)
			if !isString || accountIdStr == "" {
				return QueryResponse{
					Errors: []common.Error{
						common.ErrorBadRequest("account_id is required"),
					},
					ExecutionTimeMs: time.Since(startTime).Milliseconds(),
				}, nil
			}
			sourceDef := tableDef.SourceGenerator(context, accountIdStr, query)
			tableDef.Source = sourceDef
			sourceType = sourceDef
		}
	}
	// A table with no tenant column has nothing to scope a read to, so it is
	// open only when it is a global catalog, when the source checks the caller's
	// account itself (the agent warehouses below), or for a super admin and the
	// server's own identity (NextAuth's user lookups). Everyone else is refused,
	// whatever tenant the session carries.
	if tableDef.TenantIdColumnName == "" && !tableDef.GlobalCatalog && !checksAccountAccess(tableDef.Source) && !context.GetSecurityContext().IsSuperAdmin() {
		context.GetLogger().Warn("refused query on a table without tenant scoping", "table", query.Table)
		return QueryResponse{
			Errors: []common.Error{
				common.ErrorUnauthorized("Access Denied"),
			},
			ExecutionTimeMs: time.Since(startTime).Milliseconds(),
		}, nil
	}

	// add security context restrictions
	if context.GetSecurityContext().GetTenantId() != "" && tableDef.Source != database.AgentWarehouse && tableDef.Source != database.AgentWarehouseBigQuery && tableDef.Source != database.AgentWarehouseChronosphere {
		columnName := tableDef.TenantIdColumnName
		if columnName != "" {
			query.Where.And = append(query.Where.And, QueryWhereClause{
				Binary: map[string]map[BinaryWhereClauseType]any{
					columnName: {
						Eq: context.GetSecurityContext().GetTenantId(),
					},
				},
			})

			hasModuleGrant := tableDef.PermissionModule != "" &&
				(context.GetSecurityContext().HasPermission(tableDef.PermissionModule, "Read") || context.GetSecurityContext().HasPermission(tableDef.PermissionModule, "Write"))

			if !context.GetSecurityContext().IsSuperAdmin() && !context.GetSecurityContext().IsTenantReadAdmin() && !context.GetSecurityContext().IsTenantAdmin() && !hasModuleGrant {
				// Not a tenant-wide admin, and no tenant-scoped custom-role grant for
				// this table's module (dynamic RBAC). A Read grant — or Write, which
				// implies Read — authorizes a tenant-wide read (the tenant_id filter
				// above is the only restriction), so it skips this account-restriction
				// block entirely. Everyone else must hold an account/namespace role or
				// a scoped grant to read a subset — or, for a table with its own
				// ScopedRowFilter fallback (see below, needs no account column at
				// all), or for a TenantWideOpenToAll table, falls back to its
				// tenant-wide rows instead of being denied.
				accountIdColumnName := tableDef.AccountIdColumnName
				// A scoped custom-role grant only restricts a read by account for a
				// module AccountScopableModules actually recognizes as having one —
				// e.g. "integrations" owns no account column on any of its tables
				// (an entry relates to accounts via a junction table, never a
				// column), so an account-scoped integrations grant is inert here
				// exactly as it already is for writes (canManageIntegrationProvider).
				// Its real scoping is tenant-wide or per-entry, via ScopedRowFilter.
				scopedAccountIds := context.GetSecurityContext().ScopedAccountIdsForModule(tableDef.PermissionModule)
				if !AccountScopableModules()[tableDef.PermissionModule] {
					scopedAccountIds = nil
				}
				needsAccountColumn := slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_ACCOUNT_ADMIN_ROLE) ||
					slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_ACCOUNT_READ_ADMIN_ROLE) ||
					slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_K8S_NAMESPACE_ADMIN_ROLE) ||
					slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE) ||
					len(scopedAccountIds) > 0
				if accountIdColumnName == "" && needsAccountColumn {
					return QueryResponse{
						Errors: []common.Error{
							common.ErrorBadRequest(fmt.Sprintf("account id column not found in table %s", query.Table)),
						},
						ExecutionTimeMs: time.Since(startTime).Milliseconds(),
					}, nil
				}

				if slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_ACCOUNT_ADMIN_ROLE) || slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_ACCOUNT_READ_ADMIN_ROLE) {
					// A built-in account/namespace role reads its accounts PLUS the
					// accounts the caller's grants for this table's module are bound to:
					// account_admin on A and a grant bound to B reads both (#43860).
					accountIds := context.GetSecurityContext().ListAccountIdsWithGrants(tableDef.PermissionModule)
					if tableDef.AccountScope != nil {
						accountScope = tableAccountScope(tableDef, accountIds)
					} else {
						query.Where.And = append(query.Where.And, accountScopeClause(accountIdColumnName, accountIds, tableDef.TenantWideReadable))
					}
					accountScope = withExtraAccountScope(accountScope, tableDef, accountIds, context.GetSecurityContext().GetUserId())
				} else if slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_K8S_NAMESPACE_ADMIN_ROLE) || slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE) {
					accountIds := context.GetSecurityContext().ListAccountIdsWithGrants(tableDef.PermissionModule)
					if tableDef.AccountScope != nil {
						accountScope = tableAccountScope(tableDef, accountIds)
					} else {
						query.Where.And = append(query.Where.And, accountScopeClause(accountIdColumnName, accountIds, tableDef.TenantWideReadable))
					}
					accountScope = withExtraAccountScope(accountScope, tableDef, accountIds, context.GetSecurityContext().GetUserId())

					// The namespace filter binds only the role's accounts: a grant
					// bound to an account covers all of it.
					boundAccountIds := context.GetSecurityContext().ScopedAccountIdsForModule(tableDef.PermissionModule)
					queryWithNamespace, queryResponse, err := updateQueryWithNamespace(context, tableDef, query, context, startTime, accountIdColumnName, context.GetSecurityContext().ListAccountIds(), boundAccountIds)
					if err != nil {
						return queryResponse, err
					}
					query = queryWithNamespace
				} else if len(scopedAccountIds) > 0 {
					// Account-scoped custom-role grant (V778 scope-on-grant): the
					// caller holds no built-in account/namespace role but has a
					// scoped grant for this table's module. Restrict the read to
					// exactly the granted accounts, mirroring the built-in
					// account-role branch above. Only reachable for a table with a
					// PermissionModule (empty module -> no scoped ids -> falls
					// through to Access Denied), confining scoped grants to the
					// per-account-gateable query-engine surface.
					if tableDef.AccountScope != nil {
						accountScope = tableAccountScope(tableDef, scopedAccountIds)
					} else {
						query.Where.And = append(query.Where.And, QueryWhereClause{
							Binary: map[string]map[BinaryWhereClauseType]any{
								accountIdColumnName: {
									In: scopedAccountIds,
								},
							},
						})
					}
					accountScope = withExtraAccountScope(accountScope, tableDef, scopedAccountIds, context.GetSecurityContext().GetUserId())
				} else if tableDef.ScopedRowFilter != nil {
					if clause, ok := tableDef.ScopedRowFilter(context); ok {
						query.Where.And = append(query.Where.And, clause)
					} else {
						return QueryResponse{
							Errors: []common.Error{
								common.ErrorUnauthorized("Access Denied"),
							},
							ExecutionTimeMs: time.Since(startTime).Milliseconds(),
						}, nil
					}
				} else if tableDef.TenantWideOpenToAll {
					// No account access of any kind on this table's module: fall
					// back to its tenant-wide (account_id IS NULL) rows rather than
					// denying outright — the same resolution accountScopeClause
					// gives an account-scoped role with zero accounts. A caller
					// with real account access (the branches above) still sees
					// that account's own rows too.
					query.Where.And = append(query.Where.And, accountScopeClause(accountIdColumnName, nil, tableDef.TenantWideReadable))
				} else {
					return QueryResponse{
						Errors: []common.Error{
							common.ErrorUnauthorized("Access Denied"),
						},
						ExecutionTimeMs: time.Since(startTime).Milliseconds(),
					}, nil
				}
			}
		}
	} else if tableDef.Source == database.AgentWarehouse || tableDef.Source == database.AgentWarehouseBigQuery {
		binary := query.Where.Binary
		accountIdColumnName := tableDef.AccountIdColumnName
		if binary != nil && binary[accountIdColumnName] != nil && binary[accountIdColumnName][Eq] != nil {
			account_id := binary[accountIdColumnName][Eq]
			delete(binary, accountIdColumnName)
			query.Columns = lo.Filter(query.Columns, func(column QueryColumn, i int) bool {
				return column.Name != accountIdColumnName
			})
			// The table's PermissionModule, not the request's action key: the engine
			// is reached from other actions too (a dashboard panel, an AI tool), and
			// their grant must not open this table (as in the metastore branch).
			accountIdStr, isString := account_id.(string)
			if !isString || !context.GetSecurityContext().CanReadAccountData(accountIdStr, tableDef.PermissionModule) {
				return QueryResponse{
					Errors: []common.Error{
						common.ErrorUnauthorized("Access Denied"),
					},
					ExecutionTimeMs: time.Since(startTime).Milliseconds(),
				}, nil
			}
			queryArgs = append(queryArgs, account_id)
			queryArgs = append(queryArgs, tableDef.Source)

			if slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_K8S_NAMESPACE_ADMIN_ROLE) || slices.Contains(context.GetSecurityContext().GetRoles(), security.AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE) {
				queryWithNamespace, queryResponse, err := agentWarehouseNamespaceQuery(context, tableDef, query, startTime, accountIdStr)
				if err != nil {
					return queryResponse, err
				}
				query = queryWithNamespace
			}
			requestedAccountId = accountIdStr
		} else {
			return QueryResponse{
				Errors: []common.Error{
					common.ErrorBadRequest("account_id is required"),
				},
				ExecutionTimeMs: time.Since(startTime).Milliseconds(),
			}, nil

		}
	}

	// Handle Chronosphere differently - bypass SQL generation
	if sourceType == database.AgentWarehouseChronosphere {
		// Extract account_id for Chronosphere specifically
		binary := query.Where.Binary
		accountIdColumnName := tableDef.AccountIdColumnName
		if binary != nil && binary[accountIdColumnName] != nil && binary[accountIdColumnName][Eq] != nil {
			account_id := binary[accountIdColumnName][Eq]
			accountIdStr, isString := account_id.(string)
			if !isString || !context.GetSecurityContext().CanReadAccountData(accountIdStr, tableDef.PermissionModule) {
				return QueryResponse{
					Errors: []common.Error{
						common.ErrorUnauthorized("Access Denied"),
					},
					ExecutionTimeMs: time.Since(startTime).Milliseconds(),
				}, nil
			}
			requestedAccountId = accountIdStr
		} else {
			return QueryResponse{
				Errors: []common.Error{
					common.ErrorBadRequest("account_id is required"),
				},
				ExecutionTimeMs: time.Since(startTime).Milliseconds(),
			}, nil
		}
		return executeChronosphereQuery(context, requestedAccountId, query, tableDef, startTime)
	}

	// Fetch one extra row beyond the effective limit so a full page can be told
	// apart from a truncated one (#26060) without a second count query.
	effectiveLimit := query.Limit
	if effectiveLimit <= 0 {
		effectiveLimit = 1000
	}
	overfetchQuery := query
	overfetchQuery.Limit = effectiveLimit + 1
	if overfetchQuery.Limit <= 0 {
		// effectiveLimit was near the int max; +1 wrapped around. Don't overfetch.
		overfetchQuery.Limit = effectiveLimit
	}

	queryText, err := generateSqlQuery(context, requestedAccountId, overfetchQuery, tableDef, accountScope)
	if err != nil {
		return QueryResponse{
			Errors: []common.Error{
				common.ErrorInternal(err.Error()),
			},
			ExecutionTimeMs: time.Since(startTime).Milliseconds(),
		}, nil
	}

	context.GetLogger().Info(fmt.Sprintf("Query To Execute %s", queryText))

	rowsMap, err := executeSqlQueryWithBudget(context.GetContext(), sourceType, queryText, queryArgs, overfetchQuery.Limit, maxResponseBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			// The request is too broad, not broken: a client error that says how
			// to narrow it, logged at Warn so oversized callers can be found.
			context.GetLogger().Warn("query refused: response byte budget exceeded",
				"table", query.Table, "limit", effectiveLimit, "budget_bytes", maxResponseBytes, "detail", err.Error())
			return QueryResponse{
				Errors: []common.Error{
					{Code: http.StatusRequestEntityTooLarge, Message: ResponseTooLargeMessage(maxResponseBytes)},
				},
				ExecutionTimeMs: time.Since(startTime).Milliseconds(),
			}, ErrResponseTooLarge
		}
		if errors.Is(err, ErrQueryCancelled) {
			// The caller left before the answer was ready. Reported as its own
			// outcome, at Info, so an abandoned page does not read as a failed query.
			context.GetLogger().Info("query cancelled by caller", "table", query.Table, "detail", err.Error())
			return QueryResponse{
				Errors: []common.Error{
					common.ErrorInternal("Query cancelled by caller"),
				},
				ExecutionTimeMs: time.Since(startTime).Milliseconds(),
			}, ErrQueryCancelled
		}
		context.GetLogger().Error(err.Error())
		return QueryResponse{
			Errors: []common.Error{
				common.ErrorInternal("Unable to execute query"),
			},
			ExecutionTimeMs: time.Since(startTime).Milliseconds(),
		}, nil
	}
	hasMore := len(rowsMap) > effectiveLimit
	if hasMore {
		rowsMap = rowsMap[:effectiveLimit]
	}
	if tableDef.PostProcessRows != nil && len(rowsMap) > 0 {
		tableDef.PostProcessRows(context, rowsMap)
	}
	if tableDef.TransformRows != nil {
		rowsMap = tableDef.TransformRows(context, rowsMap)
	}
	return QueryResponse{
		Rows:            rowsMap,
		HasMore:         hasMore,
		ExecutionTimeMs: time.Since(startTime).Milliseconds(),
	}, nil
}

// executeChronosphereQuery handles Chronosphere traces queries using the agent warehouse driver
func executeChronosphereQuery(context *security.RequestContext, accountId string, query QueryRequest, tableDef TableDefinition, startTime time.Time) (QueryResponse, error) {
	// Extract Chronosphere parameters from the query
	chronosphereParams := ExtractChronosphereParams(query)

	// Convert parameters to JSON query for the agent warehouse driver
	paramsJSON, err := json.Marshal(chronosphereParams)
	if err != nil {
		return QueryResponse{
			Errors: []common.Error{
				common.ErrorInternal(fmt.Sprintf("Failed to marshal Chronosphere parameters: %v", err)),
			},
			ExecutionTimeMs: time.Since(startTime).Milliseconds(),
		}, nil
	}

	context.GetLogger().Info(fmt.Sprintf("Chronosphere Query Parameters: %s", string(paramsJSON)))

	// Use the agent warehouse SQL driver directly
	rowsMap, err := executeChronosphereAgentWarehouseQuery(string(paramsJSON), accountId)
	if err != nil {
		context.GetLogger().Error(fmt.Sprintf("Chronosphere query failed: %v", err))
		return QueryResponse{
			Errors: []common.Error{
				common.ErrorInternal(err.Error()),
			},
			ExecutionTimeMs: time.Since(startTime).Milliseconds(),
		}, nil
	}

	return QueryResponse{
		Rows:            rowsMap,
		ExecutionTimeMs: time.Since(startTime).Milliseconds(),
	}, nil
}

// executeChronosphereAgentWarehouseQuery executes a Chronosphere query using the agent warehouse SQL driver
func executeChronosphereAgentWarehouseQuery(paramsJSON, accountId string) ([]QueryRow, error) {
	// Open connection using the agent warehouse driver
	db, err := sql.Open("agent_warehouse", "agent_warehouse")
	if err != nil {
		return nil, fmt.Errorf("failed to open agent warehouse connection: %v", err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			slog.Error("Failed to close database connection", "error", err)
		}
	}()

	// Execute the query - the driver expects: accountId, provider as args, query as SQL
	// But the query content goes as the SQL parameter, and accountId/provider as arguments
	rows, err := db.Query(paramsJSON, accountId, "agent_warehouse_chronosphere")
	if err != nil {
		return nil, fmt.Errorf("failed to execute Chronosphere query: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("Failed to close database rows", "error", err)
		}
	}()

	// Get column names
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("failed to get columns: %v", err)
	}

	var queryRows []QueryRow

	for rows.Next() {
		// Create slice to hold row values
		values := make([]any, len(columns))
		scanArgs := make([]any, len(columns))
		for i := range values {
			scanArgs[i] = &values[i]
		}

		// Scan the row
		if err := rows.Scan(scanArgs...); err != nil {
			return nil, fmt.Errorf("failed to scan row: %v", err)
		}

		// Convert to QueryRow format
		queryRow := QueryRow{}
		for i, col := range columns {
			if values[i] != nil {
				queryRow[col] = values[i]
			}
		}

		queryRows = append(queryRows, queryRow)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("row iteration error: %v", err)
	}

	return queryRows, nil
}

func getAccountIdFromQuery(ctx *security.RequestContext, query QueryRequest, columnName string) string {
	if query.Where.Binary != nil && query.Where.Binary[columnName] != nil && query.Where.Binary[columnName][Eq] != nil {
		return query.Where.Binary[columnName][Eq].(string)
	}
	if query.Where.And != nil {
		for _, clause := range query.Where.And {
			if clause.Binary != nil && clause.Binary[columnName] != nil && clause.Binary[columnName][Eq] != nil {
				return clause.Binary[columnName][Eq].(string)
			}
			if clause.And != nil {
				for _, innerClause := range clause.And {
					if innerClause.Binary != nil && innerClause.Binary[columnName] != nil && innerClause.Binary[columnName][Eq] != nil {
						return innerClause.Binary[columnName][Eq].(string)
					}
				}
			}
		}
	}
	return ""
}

// neverMatchClause returns a predicate that is always false, used to fail an
// authorization scope CLOSED when the caller's set of allowed ids is empty.
// `column IS NULL AND column IS NOT NULL` can never hold for any row.
func neverMatchClause(column string) QueryWhereClause {
	return QueryWhereClause{
		And: []QueryWhereClause{
			{Binary: map[string]map[BinaryWhereClauseType]any{column: {IsNull: true}}},
			{Binary: map[string]map[BinaryWhereClauseType]any{column: {IsNull: false}}},
		},
	}
}

// scopedInClause builds an `column IN (ids)` restriction for authorization
// scoping. Unlike a raw In clause — which the SQL builder renders as the literal
// `true` for an empty list (match-all, intentional for user filters) — an empty
// ids set here yields a never-match, so a scoped user who resolves to zero
// accounts/namespaces sees nothing rather than everything in the tenant (#34582).
// tableAccountScope renders a table's AccountScope predicate for the caller's
// accounts. No accounts means no rows.
func tableAccountScope(tableDef TableDefinition, accountIds []string) string {
	if len(accountIds) == 0 {
		return "FALSE"
	}
	dialect := getDialect(tableDef.Source)
	if dialect == nil {
		return "FALSE"
	}
	return tableDef.AccountScope(accountIds, dialect.QuoteLiteral)
}

// withExtraAccountScope ANDs a table's ExtraAccountScope predicate for the
// caller's accounts into accountScope, while
// feature_conversation_target_visibility_enabled is on. No accounts means no
// rows.
func withExtraAccountScope(accountScope string, tableDef TableDefinition, accountIds []string, userId string) string {
	if tableDef.ExtraAccountScope == nil || !config.Config.FeatureConversationTargetVisibilityEnabled {
		return accountScope
	}
	extra := "FALSE"
	if dialect := getDialect(tableDef.Source); dialect != nil && len(accountIds) > 0 {
		extra = tableDef.ExtraAccountScope(accountIds, userId, dialect.QuoteLiteral)
	}
	if accountScope == "" {
		return extra
	}
	return "(" + accountScope + ") AND (" + extra + ")"
}

func scopedInClause(column string, ids []string) QueryWhereClause {
	if len(ids) == 0 {
		return neverMatchClause(column)
	}
	return QueryWhereClause{
		Binary: map[string]map[BinaryWhereClauseType]any{
			column: {
				In: ids,
			},
		},
	}
}

// accountScopeClause builds the account-id restriction injected for account-scoped
// roles. Normally this bounds the query to the caller's own accounts. When the table
// is TenantWideReadable, tenant-wide rows (account_id IS NULL) are ORed back in so
// account-scoped users still see tenant-level configuration that has no owning
// account (e.g. feature flags, #34510). The tenant_id clause appended alongside this
// still bounds the result to the caller's tenant. An empty accountIds set fails
// closed via scopedInClause (#34582): non-tenant-wide tables return nothing,
// tenant-wide tables return only their NULL-account rows.
func accountScopeClause(accountIdColumnName string, accountIds []string, tenantWideReadable bool) QueryWhereClause {
	inClause := scopedInClause(accountIdColumnName, accountIds)
	if !tenantWideReadable {
		return inClause
	}
	return QueryWhereClause{
		Or: []QueryWhereClause{
			inClause,
			{
				Binary: map[string]map[BinaryWhereClauseType]any{
					accountIdColumnName: {
						IsNull: true,
					},
				},
			},
		},
	}
}

// agentWarehouseNamespaceQuery is updateQueryWithNamespace for an
// agent-warehouse read of accountId. ExecuteQuery has already taken the
// account_id filter out of that query (the agent's source has no account
// column), so the bound-grant exemption is decided here, from accountId, and
// the filter is on namespaces alone: there is no account column to OR with.
func agentWarehouseNamespaceQuery(ctx *security.RequestContext, tableDef TableDefinition, query QueryRequest, startTime time.Time, accountId string) (QueryRequest, QueryResponse, error) {
	if slices.Contains(ctx.GetSecurityContext().ScopedAccountIdsForModule(tableDef.PermissionModule), accountId) {
		return query, QueryResponse{}, nil
	}
	return updateQueryWithNamespace(ctx, tableDef, query, ctx, startTime, tableDef.AccountIdColumnName, []string{accountId}, nil)
}

// updateQueryWithNamespace restricts a namespace-role reader to the namespaces
// they hold on accountIds. Rows of boundAccountIds — accounts a grant for the
// table's module is bound to — are exempt: the grant covers the whole account.
func updateQueryWithNamespace(ctx *security.RequestContext, tableDef TableDefinition, query QueryRequest, context *security.RequestContext, startTime time.Time, accountIdColumnName string, accountIds []string, boundAccountIds []string) (QueryRequest, QueryResponse, error) {
	namespaceColumn := tableDef.NamespaceColumnName
	if namespaceColumn != "" {
		accountId := getAccountIdFromQuery(ctx, query, accountIdColumnName)
		if accountId != "" && slices.Contains(boundAccountIds, accountId) {
			return query, QueryResponse{}, nil
		}
		accountsToCheck := accountIds
		if accountId != "" {
			accountsToCheck = []string{accountId}
		}
		namespacesToFilter := []string{}
		for _, account := range accountsToCheck {
			namespaces, err := context.GetSecurityContext().ListK8sObjectNames(account, security.K8sObjectNamespaces, security.K8sRbacPermissionTypeList)
			if err != nil {
				return query, QueryResponse{
					Errors: []common.Error{
						common.ErrorUnauthorized("Access Denied"),
					},
					ExecutionTimeMs: time.Since(startTime).Milliseconds(),
				}, common.ErrorUnauthorized("Access Denied")
			}
			namespacesToFilter = append(namespacesToFilter, namespaces...)
		}

		namespaceClause := scopedInClause(namespaceColumn, namespacesToFilter)
		if len(boundAccountIds) > 0 {
			namespaceClause = QueryWhereClause{Or: []QueryWhereClause{namespaceClause, scopedInClause(accountIdColumnName, boundAccountIds)}}
		}
		query.Where.And = append(query.Where.And, namespaceClause)
	}
	return query, QueryResponse{}, nil
}

// checksAccountAccess reports whether ExecuteQuery authorizes reads on this
// source per account (CanReadAccountData on the requested account_id) rather
// than through the tenant filter.
func checksAccountAccess(source database.DatabaseManagerType) bool {
	return source == database.AgentWarehouse || source == database.AgentWarehouseBigQuery || source == database.AgentWarehouseChronosphere
}
