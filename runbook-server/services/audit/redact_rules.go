package audit

// Secret detection inside audit values. This file is byte-identical in
// api-server/services/audit, runbook-server/services/audit and
// collector-server/cloud-collector/audit: the three modules write the same
// `audit` table and cannot import each other. TestRedactRulesCopiesMatch in
// api-server fails when they drift. The cases every copy must pass are in
// testdata/secret-redaction/corpus.json at the repository root.

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"
)

// secretValueRules redact secret shapes found inside a value string. Each one
// replaces only the secret and keeps the text around it (a flag name, the user
// in a URL, a header name) so the audit stays readable. The token shapes and
// the header, URL and command-line forms are the ones the diagnostics bundle
// redactor and llm-server's egress filter (RedactSecrets, RedactCommandLine)
// already use.
var secretValueRules = []struct {
	re   *regexp.Regexp
	repl string
}{
	// PEM private key blocks.
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`), redactedPlaceholder},
	// scheme://user:password@host keeps the scheme, user and host.
	{regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^\s/:@"'<>]+:)([^\s@"'\\<>/]+)(@)`), "${1}" + redactedPlaceholder + "${3}"},
	// Authorization: Bearer|Basic|Token|Digest <value>, scheme word optional.
	{regexp.MustCompile(`(?i)((?:proxy-)?authorization:[ \t]*(?:bearer|basic|token|digest)?[ \t]*)([^\s'"]+)`), "${1}" + redactedPlaceholder},
	// X-API-Key: <value> and the other key/token headers.
	{regexp.MustCompile(`(?i)((?:x-)?(?:api|auth|access)[-_]?(?:key|token):[ \t]*)([^\s'"]+)`), "${1}" + redactedPlaceholder},
	// A bare bearer token. "Basic" alone is left: "basic authentication" is prose.
	{regexp.MustCompile(`(?i)(\bbearer[ \t]+)[A-Za-z0-9._~+/=-]{8,}`), "${1}" + redactedPlaceholder},
	// JWTs.
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`), redactedPlaceholder},
	// AWS access key IDs. The 40-character secret key has no distinctive shape;
	// it is caught by its name (aws_secret_access_key=..., "SecretAccessKey").
	{regexp.MustCompile(`\b(?:AKIA|ASIA|AGPA|AIDA|AROA|ANPA|ANVA)[0-9A-Z]{16}\b`), redactedPlaceholder},
	// Provider tokens: OpenAI/Anthropic (sk-, sk-ant-), GitHub, GitLab, Slack,
	// Slack webhooks, Google API keys and OAuth client secrets.
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}`), redactedPlaceholder},
	{regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}`), redactedPlaceholder},
	{regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}`), redactedPlaceholder},
	{regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`), redactedPlaceholder},
	{regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), redactedPlaceholder},
	{regexp.MustCompile(`https://hooks\.slack\.com/(?:services|workflows|triggers)/[A-Za-z0-9/_-]+`), redactedPlaceholder},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`), redactedPlaceholder},
	{regexp.MustCompile(`\bGOCSPX-[A-Za-z0-9_-]{20,}`), redactedPlaceholder},
	// redis-cli -a <password> / --pass <password>.
	{regexp.MustCompile(`(?i)(redis-cli\b[^;|&\n]*?\s(?:-a|--pass))(\s+)(\S+)`), "${1}${2}" + redactedPlaceholder},
	// curl -u user:password / --user=user:password / -uuser:password keeps the
	// user; a quoted password ('p@ss!') is redacted quotes and all.
	{regexp.MustCompile(`(?i)(\bcurl\b[^;|&\n]*?\s(?:-u|--user)(?:=|[ \t]+)?['"]?[^\s:'"]+:)('[^']*'|"[^"]*"|[^\s'"]+)`), "${1}" + redactedPlaceholder},
}

var (
	// A flag named like a secret, and its value: --password x, --token=x,
	// --master-user-password x, --secret-string x, --client-secret 'x'. A value
	// that is itself a flag is left alone.
	secretFlag = regexp.MustCompile(`(?i)(\s|^)(--?[a-z0-9_.-]*(?:password|passwd|pwd|token|secret|api[-_]?key|access[-_]?key|private[-_]?key|credentials?)[a-z0-9_.-]*)(=|\s+)('[^']*'|"[^"]*"|[^\s'"=-][^\s'"]*)`)
	// Flags that name a secret rather than carry one (--secret-id app,
	// --token-file /path, --password-stdin) keep their value.
	secretFlagIdentifier = regexp.MustCompile(`(?i)[-_](?:id|ids|name|names|arn|ref|file|path|ttl|type|version|stdin|duration|expiry)$`)

	// Tools whose -p flag carries a password: -p<pw> or -p <pw>. The
	// docker family and helm only when login is their subcommand (passwordFlagLogin),
	// so docker run -p 8080:80 keeps its port mapping.
	// psql, pg_dump, pg_dumpall and pg_restore are deliberately absent: their
	// -p is the port.
	passwordFlagTool  = regexp.MustCompile(`(?i)(?:^|[\s/("'])(mysql|mysqldump|mysqladmin|mariadb|mariadb-dump|sshpass|mongo|mongosh|docker|podman|nerdctl|buildah|skopeo|helm)(?:\s|$)`)
	passwordFlagLogin = map[string]*regexp.Regexp{
		"docker":  regexp.MustCompile(`(?i)^\s+login(?:\s|$)`),
		"podman":  regexp.MustCompile(`(?i)^\s+login(?:\s|$)`),
		"nerdctl": regexp.MustCompile(`(?i)^\s+login(?:\s|$)`),
		"buildah": regexp.MustCompile(`(?i)^\s+login(?:\s|$)`),
		"skopeo":  regexp.MustCompile(`(?i)^\s+login(?:\s|$)`),
		"helm":    regexp.MustCompile(`(?i)^\s+registry\s+login(?:\s|$)`),
	}
	passwordFlagValue = regexp.MustCompile(`(\s-p)(\s+(?:'[^']*'|"[^"]*"|[^\s-][^\s]*)|'[^']*'|"[^"]*"|[^\s]+)`)
	// A shell command segment: the text between ;, |, & and newlines that are
	// not inside quotes, so -p'pa;ss' stays one value. An unpaired quote is
	// an ordinary character.
	commandSegment = regexp.MustCompile(`(?:'[^']*'|"[^"]*"|[^;|&\n'"]+|['"])+|[;|&\n]+`)

	// kubectl create secret --from-literal key=value: the value is a Secret's
	// content whatever the key is called. --from-file paths are not touched.
	fromLiteralQuoted = regexp.MustCompile(`(--from-literal(?:=|\s+))("[^"=\s]+=|'[^'=\s]+=)([^"']*)(["'])`)
	fromLiteral       = regexp.MustCompile(`(--from-literal(?:=|\s+)[^=\s'"]+=)([^\s'"]+)`)

	// NAME=value and NAME: value. The value is redacted when NAME passes
	// isSensitiveKey (PGPASSWORD=x, aws_secret_access_key = x, token: x).
	assignmentEquals = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_.-]{0,63})([ \t]*=[ \t]*)("[^"\n]*"|'[^'\n]*'|[^\s"'\\,;&|]+)`)
	// NAME: value also matches prose ("Token: expired", "password: incorrect"),
	// whose word after the colon is then redacted too. Accepted: an audit loses
	// a word, never a credential.
	assignmentColon = regexp.MustCompile(`\b([A-Za-z_][A-Za-z0-9_.-]{0,63})(:[ \t]+)("[^"\n]*"|'[^'\n]*'|[^\s"'\\,]+)`)
	// "name": "value" inside text that is not itself a JSON document, and the
	// same with shell-escaped quotes: echo "{\"password\":\"x\"}".
	assignmentJSON        = regexp.MustCompile(`"([A-Za-z_][A-Za-z0-9_.-]{0,63})"([ \t]*:[ \t]*)"((?:[^"\\\n]|\\.)*)"`)
	assignmentJSONEscaped = regexp.MustCompile(`\\"([A-Za-z_][A-Za-z0-9_.-]{0,63})\\"([ \t]*:[ \t]*)\\"((?:[^"\\\n]|\\[^"\n])*)\\"`)

	// A Kubernetes env entry in YAML text (kubectl get -o yaml): every value
	// that follows a name: line is redacted, whatever the name.
	yamlEnvPair = regexp.MustCompile(`(\bname:[ \t]*"?[A-Za-z0-9_.-]+"?[ \t]*(?:\r?\n|\\n)[ \t]*-?[ \t]*value:[ \t]*)("[^"\n]*"|'[^'\n]*'|[^\s"'\\]+)`)
)

// headerSchemes are the words that follow "Authorization:". The header rule
// already redacted the credential after them, so they are not values.
var headerSchemes = map[string]bool{"bearer": true, "basic": true, "token": true, "digest": true}

// scrubValue redacts the secrets a free-text value carries in its shape.
//
// Every rule is a linear scan, so the cost grows with the value: about 0.5 s
// for a 1 MB string (measured on a laptop), paid on the audit write path.
// Values that size are rare (command output); the write stays correct, only
// slower.
func scrubValue(s string) string {
	if strings.TrimSpace(s) == "" {
		return s
	}
	s = redactPasswordFlags(s)
	s = fromLiteralQuoted.ReplaceAllString(s, "${1}${2}"+redactedPlaceholder+"${4}")
	s = fromLiteral.ReplaceAllString(s, "${1}"+redactedPlaceholder)
	for _, r := range secretValueRules {
		s = r.re.ReplaceAllString(s, r.repl)
	}
	s = secretFlag.ReplaceAllStringFunc(s, func(m string) string {
		sub := secretFlag.FindStringSubmatch(m)
		if secretFlagIdentifier.MatchString(sub[2]) {
			return m
		}
		return sub[1] + sub[2] + sub[3] + redactedPlaceholder
	})
	s = redactSensitiveAssignments(s, assignmentJSONEscaped, `\"`)
	s = redactSensitiveAssignments(s, assignmentJSON, `"`)
	s = redactSensitiveAssignments(s, assignmentEquals, "")
	s = redactSensitiveAssignments(s, assignmentColon, "")
	s = yamlEnvPair.ReplaceAllStringFunc(s, func(m string) string {
		sub := yamlEnvPair.FindStringSubmatch(m)
		if sub[2] == `""` || sub[2] == `''` {
			return m
		}
		return sub[1] + redactedPlaceholder
	})
	return s
}

// redactPasswordFlags redacts the value of -p in each command segment run by
// a tool whose -p is a password, from the tool's name to the end of that
// segment. Other segments, and flags before the tool, are left alone, so
// "ls -p /tmp ; mysql -pX ; rm -p y" redacts only X.
func redactPasswordFlags(s string) string {
	if !passwordFlagTool.MatchString(s) {
		return s
	}
	var b strings.Builder
	for _, seg := range commandSegment.FindAllString(s, -1) {
		b.WriteString(redactSegmentPasswordFlag(seg))
	}
	return b.String()
}

func redactSegmentPasswordFlag(seg string) string {
	for _, loc := range passwordFlagTool.FindAllStringSubmatchIndex(seg, -1) {
		tool := strings.ToLower(seg[loc[2]:loc[3]])
		rest := seg[loc[3]:]
		if login, ok := passwordFlagLogin[tool]; ok && !login.MatchString(rest) {
			continue
		}
		return seg[:loc[3]] + passwordFlagValue.ReplaceAllStringFunc(rest, func(m string) string {
			sub := passwordFlagValue.FindStringSubmatch(m)
			sep := ""
			if strings.TrimLeft(sub[2], " \t") != sub[2] {
				sep = " "
			}
			return sub[1] + sep + redactedPlaceholder
		})
	}
	return seg
}

// redactSensitiveAssignments replaces group 3 of each match of re with the
// placeholder when group 1 (the name) passes isSensitiveKey. quote wraps the
// placeholder (JSON string values keep their quotes).
func redactSensitiveAssignments(s string, re *regexp.Regexp, quote string) string {
	return re.ReplaceAllStringFunc(s, func(m string) string {
		sub := re.FindStringSubmatch(m)
		name, sep, val := sub[1], sub[2], sub[3]
		if !isSensitiveKey(name) || headerSchemes[strings.ToLower(val)] {
			return m
		}
		if quote == "" && (val == `""` || val == `''`) {
			return m
		}
		if quote != "" {
			return quote + name + quote + sep + quote + redactedPlaceholder + quote
		}
		return name + sep + redactedPlaceholder
	})
}

// envKeys are the keys whose value is a set of environment variables:
// a list of {name, value} entries (Kubernetes, ECS) or a name -> value map
// (a custom tool's env_vars). Every value under them is redacted, whatever
// the variable's name.
var envKeys = map[string]bool{
	"env":                  true,
	"envvars":              true,
	"envvariables":         true,
	"environmentvariables": true,
}

// redactEnvValues redacts every non-empty string value of an env set: the
// values of a name -> value map, or the value of each {name, value} entry.
func redactEnvValues(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, val := range t {
			if s, ok := val.(string); ok && s != "" {
				t[k] = redactedPlaceholder
			} else {
				t[k] = redactGeneric(val)
			}
		}
		return t
	case []any:
		for i, item := range t {
			entry, ok := item.(map[string]any)
			if !ok {
				t[i] = redactGeneric(item)
				continue
			}
			if vk := pairValueKey(entry); vk != "" {
				if s, ok := entry[vk].(string); ok && s != "" {
					entry[vk] = redactedPlaceholder
				}
			}
			t[i] = redactGeneric(entry)
		}
		return t
	default:
		return redactGeneric(v)
	}
}

// pairValueKey returns the key holding the value when m is a {name, value}
// entry (any letter case, as Kubernetes and ECS spell it), or "".
func pairValueKey(m map[string]any) string {
	var hasName bool
	var valueKey string
	for k := range m {
		switch strings.ToLower(k) {
		case "name":
			hasName = true
		case "value":
			valueKey = k
		}
	}
	if hasName {
		return valueKey
	}
	return ""
}

// redactSensitivePair redacts the value of a {name, value} entry whose name
// passes isSensitiveKey ({"name": "DB_PASSWORD", "value": "x"}).
func redactSensitivePair(m map[string]any) {
	vk := pairValueKey(m)
	if vk == "" {
		return
	}
	for k, n := range m {
		if strings.ToLower(k) != "name" {
			continue
		}
		if name, ok := n.(string); ok && isSensitiveKey(name) {
			if s, ok := m[vk].(string); ok && s != "" {
				m[vk] = redactedPlaceholder
			}
		}
	}
}

// decodeBytes turns []byte values into what they hold before the payload is
// JSON-encoded. Row scans return jsonb and text columns as []byte, which
// encoding/json writes as base64, out of reach of every key and value rule.
// JSON bytes become the decoded value, other UTF-8 bytes a string, a nil
// slice nil (null); anything else is left as it is. Maps and slices are copied, never modified,
// and a nil map or slice stays nil, so it is still stored as null rather than {} or [].
func decodeBytes(v any) any {
	switch t := v.(type) {
	case []byte:
		if t == nil {
			return nil // stored as null, as before
		}
		if json.Valid(t) {
			return json.RawMessage(append([]byte(nil), t...))
		}
		if utf8.Valid(t) {
			return string(t)
		}
		return t
	case map[string]any:
		if t == nil {
			return nil
		}
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = decodeBytes(val)
		}
		return out
	case []map[string]any:
		if t == nil {
			return nil
		}
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = decodeBytes(val)
		}
		return out
	case []any:
		if t == nil {
			return nil
		}
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = decodeBytes(val)
		}
		return out
	default:
		return v
	}
}
