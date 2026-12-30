package cloud

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/relay"
	"time"
)

// ExecutorRefusedError reports a command cloud-collector answered with a
// failure status instead of a process result, such as credentials it could not
// assume. Transport failures are returned as plain errors.
type ExecutorRefusedError struct {
	StatusCode int
	Message    string
}

func (e *ExecutorRefusedError) Error() string {
	return fmt.Sprintf("cloud CLI executor: %s", e.Message)
}

type executeV2Response struct {
	Data   CliExecutionResult `json:"data"`
	Errors []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// ExecuteV2 runs exactly one cloud CLI process. Command exits, including
// non-zero exits and timeouts, are returned as structured results; transport,
// authentication, and executor failures are returned as errors.
func ExecuteV2(cloudCliRequest CloudExecuteCliCommandRequest) (CliExecutionResult, error) {
	headersMap := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
		"x-tenant-id":  cloudCliRequest.TenantID,
		"x-user-id":    cloudCliRequest.UserID,
		"x-nb-source":  "llm-server",
	}
	if config.Config.CloudCollectorServerUrl == "" {
		return CliExecutionResult{}, errors.New("cloud: cloud collector server url not set")
	}
	if config.Config.CloudCollectorServerToken != "" {
		headersMap["X-ACTION-TOKEN"] = config.Config.CloudCollectorServerToken
	}
	timeout := time.Duration(config.Config.CloudCollectorRequestTimeoutSeconds) * time.Second
	resp, err := common.HttpPost(fmt.Sprintf("%s/v1/cloud/execute_cli_v2", config.Config.CloudCollectorServerUrl), common.HttpWithHeaders(headersMap), common.HttpWithJsonBody(map[string]any{
		"account_id": cloudCliRequest.AccountID,
		"command":    cloudCliRequest.Command,
	}), common.HttpWithTimeout(timeout))
	if err != nil {
		return CliExecutionResult{}, fmt.Errorf("cloud CLI executor unavailable: %w", describeTimeout(err, timeout))
	}
	defer func() {
		if closeErr := resp.Body.Close(); closeErr != nil {
			slog.Error("cloud: failed to close v2 response body", "error", closeErr)
		}
	}()
	body, err := readReply(resp.Body)
	if err != nil {
		return CliExecutionResult{}, fmt.Errorf("cloud CLI response: %w", describeTimeout(err, timeout))
	}
	if resp.StatusCode != http.StatusOK {
		message := http.StatusText(resp.StatusCode)
		var decoded executeV2Response
		if err := json.Unmarshal(body, &decoded); err == nil && len(decoded.Errors) > 0 && decoded.Errors[0].Message != "" {
			message = decoded.Errors[0].Message
		}
		return CliExecutionResult{}, &ExecutorRefusedError{StatusCode: resp.StatusCode, Message: message}
	}
	var decoded executeV2Response
	if err := json.Unmarshal(body, &decoded); err != nil {
		return CliExecutionResult{}, fmt.Errorf("cloud CLI response decode: %w", err)
	}
	return decoded.Data, nil
}

func Execute(cloudCliRequest CloudExecuteCliCommandRequest) (map[string]any, error) {
	data := make(map[string]any)

	headersMap := map[string]string{
		"Content-Type": "application/json",
		"Accept":       "application/json",
	}

	if config.Config.CloudCollectorServerUrl == "" {
		return map[string]any{}, errors.New("cloud: cloud collector server url not set")
	}
	if config.Config.CloudCollectorServerToken != "" {
		headersMap["X-ACTION-TOKEN"] = config.Config.CloudCollectorServerToken
	}
	headersMap["x-tenant-id"] = cloudCliRequest.TenantID
	headersMap["x-user-id"] = cloudCliRequest.UserID
	headersMap["x-nb-source"] = "llm-server"

	resp, err := common.HttpPost(fmt.Sprintf("%s/v1/cloud/execute_cli", config.Config.CloudCollectorServerUrl), common.HttpWithHeaders(headersMap), common.HttpWithJsonBody(map[string]any{
		"account_id": cloudCliRequest.AccountID,
		"command":    cloudCliRequest.Command,
	}))

	if err != nil {
		slog.Error("unable to access cloud server", "error", err)
		return data, fmt.Errorf("unable to access cloud server %v", err)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Error("cloud: failed to close response body", "error", err)
		}
	}()
	jsonBody, err := readReply(resp.Body)
	if err != nil {
		return data, err
	}

	responseData := map[string]any{}
	err = common.UnmarshalJson(jsonBody, &responseData)
	if err != nil {
		return data, err
	}

	if resp.StatusCode != 200 {
		slog.Error("failed to fetch data from cloud", "status", resp.StatusCode, "data", string(jsonBody))
	}

	return responseData, nil
}

// readReply reads a cloud-collector reply up to the limit relay replies have (#43421).
func readReply(body io.Reader) ([]byte, error) {
	limit := relay.MaxResponseBytes()
	if limit <= 0 {
		return io.ReadAll(body)
	}
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("cloud: reply over %.1f MB, so it was discarded; ask for less data (a narrower query, a filter or a limit)", float64(limit)/(1<<20))
	}
	return data, nil
}

// describeTimeout tells the model what to do when cloud-collector did not answer
// within the request timeout (#43421); other errors pass through unchanged.
func describeTimeout(err error, timeout time.Duration) error {
	var netErr net.Error
	if timeout <= 0 || !errors.As(err, &netErr) || !netErr.Timeout() {
		return err
	}
	slog.Warn("cloud: cloud-collector did not answer in time", "timeout", timeout, "error", err)
	return &collectorTimeoutError{timeout: timeout, err: err}
}

// collectorTimeoutError shows the model only what to do; the transport error,
// with cloud-collector's internal URL, stays in the log and behind Unwrap.
type collectorTimeoutError struct {
	timeout time.Duration
	err     error
}

func (e *collectorTimeoutError) Error() string {
	return fmt.Sprintf("no answer within %ds, so the call was stopped; run a narrower command (a shorter time range, a filter or a limit), or try again later if a small command also times out", int(e.timeout.Seconds()))
}

func (e *collectorTimeoutError) Unwrap() error { return e.err }
