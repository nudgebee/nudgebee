package main

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type WorkspaceExecuteRequest struct {
	AccountId  string         `json:"account_id"`
	Tool       string         `json:"tool"`
	Command    string         `json:"command"`
	Arguments  map[string]any `json:"arguments"`
	ConfigName string         `json:"config_name"`
}

type WorkspaceExecuteResponse struct {
	Result any    `json:"result"`
	Error  string `json:"error"`
}

const workspaceExecuteHTTPTimeout = 150 * time.Second

// kubectl output is requested gzip-compressed: the cluster agent then streams
// it into the compressor instead of holding it raw, and every hop back to this
// shim carries the compressed size. A command that printed hundreds of MB used
// to OOM-kill the agent. The output is decompressed only here, straight to
// stdout. A server or agent that does not support it returns plain stdout, so
// the reply's output_encoding decides how it is read.
const (
	outputEncodingParam = "output_encoding"
	outputEncodingGzip  = "gzip"
)

func requestArguments(toolName string) map[string]any {
	if toolName == "kubectl" {
		return map[string]any{outputEncodingParam: outputEncodingGzip}
	}
	return map[string]any{}
}

// writeExecResult writes a command result of the {stdout, stderr} shape to the
// given writers, adding the trailing newline the output lacks. It reports false
// when the result is not of that shape.
func writeExecResult(result map[string]any, stdout, stderr io.Writer) (bool, error) {
	errText, hasStderr := result["stderr"].(string)
	if result[outputEncodingParam] == outputEncodingGzip {
		encoded, _ := result["stdout_gzip_b64"].(string)
		if err := writeGzipBase64(stdout, encoded); err != nil {
			return true, err
		}
	} else {
		text, hasStdout := result["stdout"].(string)
		if !hasStdout && !hasStderr {
			return false, nil
		}
		writeLine(stdout, text)
	}
	writeLine(stderr, errText)
	return true, nil
}

func writeLine(w io.Writer, text string) {
	if text == "" {
		return
	}
	_, _ = io.WriteString(w, text)
	if !strings.HasSuffix(text, "\n") {
		_, _ = io.WriteString(w, "\n")
	}
}

// writeGzipBase64 decodes base64-encoded gzip data to w as it reads it, so the
// decompressed output is never held in memory.
func writeGzipBase64(w io.Writer, encoded string) error {
	zr, err := gzip.NewReader(base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)))
	if err != nil {
		return fmt.Errorf("decode compressed output: %w", err)
	}
	defer func() {
		_ = zr.Close()
	}()
	tw := &trailWriter{w: w}
	if _, err := io.Copy(tw, zr); err != nil {
		return fmt.Errorf("decode compressed output: %w", err)
	}
	if tw.n > 0 && tw.last != '\n' {
		_, _ = io.WriteString(w, "\n")
	}
	return nil
}

// trailWriter remembers the last byte written, to add a missing final newline.
type trailWriter struct {
	w    io.Writer
	n    int64
	last byte
}

func (t *trailWriter) Write(p []byte) (int, error) {
	n, err := t.w.Write(p)
	if n > 0 {
		t.n += int64(n)
		t.last = p[n-1]
	}
	return n, err
}

func resultExitCode(result any) int {
	read := func(value any) int {
		switch code := value.(type) {
		case float64:
			if code >= 1 && code <= 255 {
				return int(code)
			}
		case int:
			if code >= 1 && code <= 255 {
				return code
			}
		}
		return 0
	}

	switch value := result.(type) {
	case map[string]any:
		return read(value["exit_code"])
	case string:
		var decoded map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(value)), &decoded) == nil {
			return read(decoded["exit_code"])
		}
	}
	return 0
}

func main() {
	// 1. Read Configuration
	llmServerUrl := os.Getenv("NB_LLM_SERVER_URL")
	accountId := os.Getenv("NB_ACCOUNT_ID")
	token := os.Getenv("NB_WORKSPACE_TOKEN")
	configName := os.Getenv("NB_TOOL_CONFIG_NAME")

	if llmServerUrl == "" || accountId == "" || token == "" {
		fmt.Fprintf(os.Stderr, "Error: Missing required environment variables (NB_LLM_SERVER_URL, NB_ACCOUNT_ID, NB_WORKSPACE_TOKEN)\n")
		os.Exit(1)
	}

	// 2. Identify Tool
	// We use os.Args[0] because os.Executable() resolves symlinks to the target binary (shim),
	// but we need to know the name it was invoked as (e.g., kubectl, helm).
	toolName := filepath.Base(os.Args[0])

	// 3. Construct Command with Proper Quoting
	quote := func(s string) string {
		if s == "" {
			return "''"
		}
		if !strings.ContainsAny(s, " \t\n'\"`$|&;<>()\\") {
			return s
		}
		return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
	}

	args := make([]string, 0, len(os.Args))
	// Always use the detected toolName as the first argument (command)
	args = append(args, toolName)
	for _, arg := range os.Args[1:] {
		args = append(args, quote(arg))
	}
	fullCommand := strings.Join(args, " ")

	// 4. Construct Payload
	payload := WorkspaceExecuteRequest{
		AccountId:  accountId,
		Tool:       toolName,
		Command:    fullCommand,
		Arguments:  requestArguments(toolName),
		ConfigName: configName,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: Failed to marshal payload: %v\n", err)
		os.Exit(1)
	}

	// 5. Send Request
	url := fmt.Sprintf("%s/api/v1/workspace/execute", strings.TrimRight(llmServerUrl, "/"))
	req, err := http.NewRequest("POST", url, bytes.NewBuffer(payloadBytes))
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: Failed to create request: %v\n", err)
		os.Exit(1)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Workspace-Token", token)

	client := &http.Client{
		// Cloud-collector defaults to a 120-second process timeout. Leave room
		// for proxying and response serialization so its structured timeout and
		// exit status reach the caller instead of becoming a client timeout.
		Timeout: workspaceExecuteHTTPTimeout,
	}

	resp, err := client.Do(req)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: Request failed: %v\n", err)
		os.Exit(1)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// 6. Handle Response
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: Failed to read response: %v\n", err)
		os.Exit(1)
	}

	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(os.Stderr, "Error: Server returned %d: %s\n", resp.StatusCode, string(body))
		os.Exit(1)
	}

	var result WorkspaceExecuteResponse
	if err := json.Unmarshal(body, &result); err != nil {
		fmt.Fprintf(os.Stderr, "Error: Failed to parse response: %v\nResponse: %s\n", err, string(body))
		os.Exit(1)
	}

	// 7. Output Result
	if result.Result != nil {
		outputToPrint := ""
		isJSON := false

		switch v := result.Result.(type) {
		case string:
			outputToPrint = v
			// Check if this string is itself a JSON object
			trimmed := strings.TrimSpace(v)
			if strings.HasPrefix(trimmed, "{") {
				var inner map[string]any
				if err := json.Unmarshal([]byte(trimmed), &inner); err == nil {
					handled, err := writeExecResult(inner, os.Stdout, os.Stderr)
					if err != nil {
						fmt.Fprintf(os.Stderr, "Error: %v\n", err)
						os.Exit(1)
					}
					isJSON = handled
				}
			}
		case map[string]any:
			// Check for standard execution output format
			handled, err := writeExecResult(v, os.Stdout, os.Stderr)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			if handled {
				isJSON = true
			} else {
				// Fallback: pretty print the whole object
				out, _ := json.MarshalIndent(v, "", "  ")
				outputToPrint = string(out)
			}
		default:
			outputToPrint = fmt.Sprintf("%v", v)
		}

		if !isJSON && outputToPrint != "" {
			fmt.Print(outputToPrint)
			if !strings.HasSuffix(outputToPrint, "\n") {
				fmt.Println()
			}
		}
	}

	if result.Error != "" {
		fmt.Fprintf(os.Stderr, "Error from tool: %s\n", result.Error)
		if exitCode := resultExitCode(result.Result); exitCode != 0 {
			os.Exit(exitCode)
		}
		os.Exit(1)
	}
}
