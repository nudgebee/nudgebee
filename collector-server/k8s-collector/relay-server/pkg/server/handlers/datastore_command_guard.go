package handlers

// Datastore command guard.
//
// The relay runs a datastore command (redis-cli, rabbitmqadmin, kcat, mysql,
// psql, sqlcmd, clickhouse client, curl against the RabbitMQ management
// API, or the argocd CLI) through a POSIX shell, in a pod whose environment holds the
// integration's stored credentials. We add the host and the credentials as
// options at the front of the command. The rest of the command is written by
// the AI or by a runbook author, and text in an alert, log or ticket can steer
// what the AI writes. So the rest of the command must not be able to:
//
//   - name another host, port, user, password, config file or connection
//     string (most of these CLIs let a later option override an earlier one,
//     so `redis-cli -h $REDIS_HOST ... -h other` connects to `other` with our
//     credentials);
//   - run a second command, substitute one, or expand an environment variable
//     (`; curl other -d $REDIS_PASSWORD`, `$(...)`, `"$MYSQL_PASSWD"`);
//   - use a client meta-command that reconnects or runs a local shell
//     (mysql `connect` / `system`, psql `\c` / `\!`, sqlcmd `:connect` / `!!`,
//     sqlplus `HOST`).
//
// The command is split into words the way the shell would split it, without
// evaluating anything, and checked against a per-CLI table of the options
// that change where the client connects. Long options are matched by prefix
// as well, because mysql, psql, rabbitmqadmin and clickhouse accept any
// unambiguous abbreviation (`--hos=x` means `--host=x`); argocd does not, so
// its long options are matched exactly.
//
// This file is kept byte-identical (apart from the package line) in:
//
//	llm/llm-server/tools/datastore_command_guard.go
//	collector-server/k8s-collector/relay-server/pkg/server/handlers/datastore_command_guard.go
//	runbook-server/services/relay/datastore_command_guard.go
//
// TestDatastoreCommandGuardTwinsIdentical fails when the copies drift.

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// dsWord is one word of a command as the shell would split it.
type dsWord struct {
	value   string // the word with quotes and escapes removed; `$` kept literally
	expands bool   // a `$` outside single quotes: the shell would expand it
}

// dsRefuse prefixes every refusal so callers and logs can tell it apart.
func dsRefuse(format string, args ...any) error {
	return fmt.Errorf("datastore command refused: "+format+
		". The integration's host and credentials are added automatically; do not set connection options, environment variables or shell operators", args...)
}

// dsSplitPipeline splits cmd into pipeline stages of words. It refuses
// everything that would make the shell do more than run one command, or a
// command piped into read-only filters: `;`, `&`, `<`, `>`, `(`, `)`,
// backticks, newlines, `||`, comments, and brace expansion.
func dsSplitPipeline(cmd string) ([][]dsWord, error) {
	var (
		stages     [][]dsWord
		words      []dsWord
		cur        strings.Builder
		inWord     bool
		expands    bool
		braceOpen  bool // an unquoted `{` in the current word
		braceSplit bool // an unquoted `,` or `..` in the current word
		glob       bool // an unquoted `*`, `?` or `[` in the current word
	)
	endWord := func() error {
		if !inWord {
			return nil
		}
		if braceOpen && braceSplit {
			return dsRefuse("brace expansion is not allowed (quote the word)")
		}
		if glob && dsGlobReachesSecret(cur.String()) {
			return dsRefuse("a glob that can match the pod's environment or secrets is not allowed (quote the word)")
		}
		words = append(words, dsWord{value: cur.String(), expands: expands})
		cur.Reset()
		inWord, expands, braceOpen, braceSplit, glob = false, false, false, false, false
		return nil
	}
	endStage := func() error {
		if len(words) == 0 {
			return dsRefuse("empty pipeline stage")
		}
		stages = append(stages, words)
		words = nil
		return nil
	}

	r := []rune(cmd)
	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case c == ' ' || c == '\t':
			if err := endWord(); err != nil {
				return nil, err
			}
		case c == '\n' || c == '\r':
			return nil, dsRefuse("a newline would start a second command")
		case c == '|':
			if i+1 < len(r) && (r[i+1] == '|' || r[i+1] == '&') {
				return nil, dsRefuse("%q is not allowed", string(r[i:i+2]))
			}
			if err := endWord(); err != nil {
				return nil, err
			}
			if err := endStage(); err != nil {
				return nil, err
			}
		case strings.ContainsRune(";&<>()`", c):
			return nil, dsRefuse("shell operator %q is not allowed", string(c))
		case c == '#' && !inWord:
			return nil, dsRefuse("a shell comment is not allowed")
		case c == '\\':
			if i+1 >= len(r) {
				return nil, dsRefuse("trailing backslash")
			}
			i++
			if r[i] == '\n' || r[i] == '\r' {
				return nil, dsRefuse("a line continuation is not allowed")
			}
			cur.WriteRune(r[i])
			inWord = true
		case c == '\'':
			end := -1
			for j := i + 1; j < len(r); j++ {
				if r[j] == '\'' {
					end = j
					break
				}
			}
			if end < 0 {
				return nil, dsRefuse("unterminated single quote")
			}
			cur.WriteString(string(r[i+1 : end]))
			inWord = true
			i = end
		case c == '"':
			closed := false
			for i++; i < len(r); i++ {
				d := r[i]
				if d == '"' {
					closed = true
					break
				}
				if d == '`' {
					return nil, dsRefuse("command substitution is not allowed")
				}
				if d == '$' {
					expands = true
				}
				if d == '\\' && i+1 < len(r) && strings.ContainsRune("$`\"\\\n", r[i+1]) {
					i++
					if r[i] == '\n' {
						continue
					}
					cur.WriteRune(r[i])
					continue
				}
				cur.WriteRune(d)
			}
			if !closed {
				return nil, dsRefuse("unterminated double quote")
			}
			inWord = true
		default:
			if c == '$' {
				expands = true
			}
			if c == '{' && (i == 0 || r[i-1] != '$') {
				braceOpen = true
			}
			if c == ',' || (c == '.' && i+1 < len(r) && r[i+1] == '.') {
				braceSplit = true
			}
			if c == '*' || c == '?' || c == '[' {
				glob = true
			}
			cur.WriteRune(c)
			inWord = true
		}
	}
	if err := endWord(); err != nil {
		return nil, err
	}
	if err := endStage(); err != nil {
		return nil, err
	}
	return stages, nil
}

// dsFilterSpec describes a read-only filter a datastore command may be piped
// into (the tool prompts teach `... | jq '...'`). Filters run in the same pod,
// so they may read only their input: operands beyond the filter's own
// expression (jq's program, grep's pattern, tr's sets) would name files.
type dsFilterSpec struct {
	valueShort string   // short options that take a value
	valueLong  []string // long options that take a value
	operands   int      // non-file operands allowed
}

var dsPipeFilters = map[string]dsFilterSpec{
	"jq":     {valueLong: []string{"indent"}, operands: 1},
	"grep":   {valueShort: "eABCm", valueLong: []string{"regexp", "after-context", "before-context", "context", "max-count", "label"}, operands: 1},
	"egrep":  {valueShort: "eABCm", valueLong: []string{"regexp", "after-context", "before-context", "context", "max-count", "label"}, operands: 1},
	"fgrep":  {valueShort: "eABCm", valueLong: []string{"regexp", "after-context", "before-context", "context", "max-count", "label"}, operands: 1},
	"head":   {valueShort: "nc", valueLong: []string{"lines", "bytes"}},
	"tail":   {valueShort: "nc", valueLong: []string{"lines", "bytes"}},
	"sort":   {valueShort: "ktS", valueLong: []string{"key", "field-separator", "buffer-size", "parallel", "sort"}},
	"uniq":   {valueShort: "fsw", valueLong: []string{"skip-fields", "skip-chars", "check-chars"}},
	"wc":     {},
	"cut":    {valueShort: "bcdf", valueLong: []string{"bytes", "characters", "delimiter", "fields", "output-delimiter"}},
	"tr":     {operands: 2},
	"column": {valueShort: "csoNRHWE", valueLong: []string{"columns", "separator", "output-separator", "table-columns", "table-right", "table-hide", "table-wrap", "table-noextreme"}},
}

// dsSecretRoots are the top-level directories that hold the pod's secrets.
var dsSecretRoots = []string{"proc", "dev", "run", "var"}

// dsGlobReachesSecret reports whether a word with an unquoted `*`, `?` or `[`
// could expand to a file under one of dsSecretRoots, from / or any working
// directory. A key pattern like `sessions/*`, a single-component pattern like
// `user:*`, or a URL like `/api/queues?columns=name` cannot, so they stay
// allowed.
func dsGlobReachesSecret(word string) bool {
	p := path.Clean(word)
	for {
		trimmed := strings.TrimPrefix(strings.TrimLeft(p, "/"), "../")
		if trimmed == p {
			break
		}
		p = trimmed
	}
	first, rest, found := strings.Cut(p, "/")
	if !found || rest == "" {
		return false
	}
	for _, root := range dsSecretRoots {
		if ok, _ := path.Match(first, root); ok {
			return true
		}
	}
	return false
}

// dsSecretPath matches words that name a path holding the pod's secrets: the
// process environment and command lines under /proc (also reachable through
// /dev/fd and /dev/stdin) and the service account token under /run/secrets.
var dsSecretPath = regexp.MustCompile(`(?i)(^|/)proc(/|$)|(^|/)dev/(fd|std)|run/secrets|serviceaccount`)

// jq can print the environment (`env`, `$ENV`) and read files.
var (
	dsJqEnv         = regexp.MustCompile(`(^|[^.\w$"])env($|[^\w"])|\$\s*ENV\b|\$__prog|input_filename`)
	dsGrepRecursive = regexp.MustCompile(`^(-[A-Za-z]*[rRdf]|--(recursive|dereference-recursive|directories|file))`)
	dsJqFileOption  = []string{"--rawfile", "--slurpfile", "--argfile", "--from-file", "--library-path", "-f", "-L"}
	// GNU sort runs --compress-program when it spills to disk; getopt_long
	// accepts any unambiguous prefix of it.
	dsSortExecOption = "compress-program"
)

func dsCheckFilterStage(stage []dsWord) error {
	name := stage[0].value
	spec, ok := dsPipeFilters[name]
	if !ok {
		return dsRefuse("piping into %q is not allowed (allowed: jq, grep, head, tail, sort, uniq, wc, cut, tr, column)", name)
	}
	operands, endOfOptions := 0, false
	for i := 1; i < len(stage); i++ {
		w := stage[i]
		if w.expands {
			return dsRefuse("environment variables and $ expansions are not allowed (%q)", w.value)
		}
		v := w.value
		switch {
		case v == "-": // stdin
		case endOfOptions || !strings.HasPrefix(v, "-"):
			operands++
			if operands > spec.operands {
				return dsRefuse("%s may read only its input here, not a file (%q)", name, v)
			}
		case v == "--":
			endOfOptions = true
		case name == "jq" && (v == "--arg" || v == "--argjson"):
			i += 2
		case name == "jq" && (v == "--args" || v == "--jsonargs"):
			endOfOptions, spec.operands = true, len(stage) // the rest are values, not files
		case strings.HasPrefix(v, "--"):
			opt, _, hasValue := strings.Cut(v[2:], "=")
			if !hasValue && slices.Contains(spec.valueLong, opt) {
				i++
			}
			if strings.HasSuffix(name, "grep") && (opt == "regexp") {
				spec.operands = 0
			}
		default:
			for j, c := range v[1:] {
				if strings.ContainsRune(spec.valueShort, c) {
					if j == len(v)-2 {
						i++
					}
					if strings.HasSuffix(name, "grep") && c == 'e' {
						spec.operands = 0
					}
					break
				}
			}
		}
		if strings.HasSuffix(name, "grep") && dsGrepRecursive.MatchString(w.value) {
			return dsRefuse("grep may not read files (-r, -d, -f)")
		}
		if name == "sort" && strings.HasPrefix(w.value, "--c") {
			if opt, _, _ := strings.Cut(w.value[2:], "="); strings.HasPrefix(dsSortExecOption, opt) {
				return dsRefuse("sort --compress-program is not allowed")
			}
		}
		if name != "jq" {
			continue
		}
		if dsJqEnv.MatchString(w.value) {
			return dsRefuse("jq may not read the environment")
		}
		if len(v) > 1 && v[0] == '-' && v[1] != '-' && strings.ContainsAny(v[1:], "fL") {
			return dsRefuse("jq options -f and -L are not allowed")
		}
		for _, opt := range dsJqFileOption {
			if w.value == opt || strings.HasPrefix(w.value, opt+"=") || (opt == "-L" && strings.HasPrefix(w.value, "-L")) {
				return dsRefuse("jq option %s is not allowed", opt)
			}
		}
	}
	return nil
}

// dsCLISpec lists, for one client, the options that would change where it
// connects or which credentials it uses.
type dsCLISpec struct {
	denyLong   []string // long option names (after `--`), `_` written as `-`
	denyShort  string   // short option letters
	valueShort string   // short options known to take a value (the rest of the word, or the next word)
	valueLong  []string // long options known to take a value
	stripLoose bool     // mysql/mariadb: `--loose-host` means `--host`
	exactLong  bool     // long options are not abbreviated (pflag: argocd)
	// checkValue vets the value of a value-taking option; name is "-c" or "--command".
	checkValue func(name, value string) error
	// checkPositional vets a word that is not an option or an option's value.
	checkPositional func(word string) error
}

var (
	// Kafka client properties that pick the brokers or the credentials.
	dsKafkaDeniedProps = []string{"bootstrap.servers", "metadata.broker.list", "sasl.", "security.protocol", "ssl.",
		"enable.ssl.certificate.verification", "plugin.library.paths", "dump"}

	// mysql/mariadb client commands that reconnect, run a local shell, or
	// read/write local files. Long forms are recognised at the start of a
	// statement: the start of the text or after `;`, `\g` or `\G`, once
	// comments are skipped (`delimiter` is refused so these stay the only
	// statement ends). Short forms (`\r`, `\!`, `\d`, ...) anywhere outside
	// quotes.
	dsMysqlCommandLong  = regexp.MustCompile(`(?i)(^|;)\s*(connect|system|pager|tee|source|edit|delimiter)\b`)
	dsMysqlCommandShort = regexp.MustCompile(`\\[r!PT.ed]`)
	dsMysqlStatementEnd = regexp.MustCompile(`\\[gG]`)
	dsSQLComments       = regexp.MustCompile(`(?m)(--[ \t].*$|#.*$)|/\*[\s\S]*?\*/`)

	// `LOAD DATA LOCAL INFILE` (mysql) and `FROM INFILE` / `INTO OUTFILE`
	// (clickhouse) make the client read or write a local file. The path is a
	// string literal whose escapes can hide it, so the keyword is refused.
	dsSQLLocalFile = regexp.MustCompile(`(?i)\b(infile|outfile|dumpfile)\b`)

	// The psql backslash commands a `-c` may run: describe, list, timing and
	// echo. `\c`, `\!`, `\o |cmd`, `\copy ... program`, `\setenv`, `\getenv`
	// and the rest are refused. Backquoted text in a meta-command's arguments
	// runs in a shell and `:name` interpolates a variable, so neither may
	// appear there.
	dsPsqlAllowedMeta = regexp.MustCompile("^\\\\(d[A-Za-z]*|l|x|conninfo|timing|echo|\\?)[+S]*(\\s+[^\\\\|`:]*)?$")

	// sqlcmd commands start a line with `:` (`:connect`, `:r`, `:out`) or `!!`
	// (shell). `$(NAME)` is a scripting variable, which sqlcmd also fills from
	// the environment.
	dsSqlcmdCommand = regexp.MustCompile(`(?m)^\s*(:|!!)`)

	// `\copy (...) to program 'cmd'` runs cmd locally before the server sees
	// the query.
	dsPsqlCopyProgram = regexp.MustCompile(`(?i)\b(to|from)\s+program\b`)
)

// dsSQLLiterals matches quoted strings and identifiers, inside which the
// mysql client does not read client commands.
var dsSQLLiterals = regexp.MustCompile("'(?:[^'\\\\]|\\\\.)*'|\"(?:[^\"\\\\]|\\\\.)*\"|`[^`]*`")

func dsCheckLocalFileSQL(sql string) error {
	if dsSQLLocalFile.MatchString(dsSQLLiterals.ReplaceAllString(sql, "''")) {
		return dsRefuse("reading or writing a local file from SQL (INFILE, OUTFILE) is not allowed")
	}
	return nil
}

func dsCheckMysqlSQL(sql string) error {
	if err := dsCheckLocalFileSQL(sql); err != nil {
		return err
	}
	sql = dsSQLLiterals.ReplaceAllString(sql, "''")
	if dsMysqlCommandShort.MatchString(sql) {
		return dsRefuse("mysql client commands (connect, system, pager, tee, source, delimiter, \\r, \\!) are not allowed")
	}
	sql = dsSQLComments.ReplaceAllString(sql, " ")
	sql = dsMysqlStatementEnd.ReplaceAllString(sql, ";")
	if dsMysqlCommandLong.MatchString(sql) || dsMysqlCommandShort.MatchString(sql) {
		return dsRefuse("mysql client commands (connect, system, pager, tee, source, delimiter, \\r, \\!) are not allowed")
	}
	return nil
}

func dsCheckSqlcmdSQL(sql string) error {
	if dsSqlcmdCommand.MatchString(sql) {
		return dsRefuse("sqlcmd commands (:connect, :r, :out, !!) are not allowed")
	}
	if strings.Contains(sql, "$(") {
		return dsRefuse("sqlcmd scripting variables $(...) are not allowed")
	}
	return nil
}

// dsCheckPsqlCommand vets a psql -c value: SQL, or one allowed meta-command.
func dsCheckPsqlCommand(value string) error {
	if v := strings.TrimSpace(value); strings.HasPrefix(v, `\`) && !dsPsqlAllowedMeta.MatchString(v) {
		return dsRefuse("psql meta-command %q is not allowed (only \\d..., \\l, \\x, \\conninfo, \\timing, \\echo, \\?)", strings.Fields(v)[0])
	}
	return nil
}

func dsCheckPsqlConninfo(v string) error {
	if strings.Contains(v, "=") || strings.Contains(v, "://") {
		return dsRefuse("a connection string is not allowed")
	}
	return nil
}

var dsCLISpecs = map[string]dsCLISpec{
	"redis-cli": {
		denyLong:   []string{"host", "port", "socket", "user", "pass", "askpass", "cluster", "uri", "eval", "rdb", "functions-rdb"},
		denyShort:  "hpsau",
		valueShort: "nri",
	},
	"rabbitmqadmin": {
		denyLong:   []string{"host", "port", "username", "password", "base-uri", "node", "config"},
		denyShort:  "HPupUNc",
		valueShort: "VdfS",
	},
	"kcat": {
		denyShort:  "bF",
		valueShort: "tpocfDKkXsrGmH",
		checkValue: func(name, value string) error {
			if name != "-X" {
				return nil
			}
			key, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(value)), "=")
			for _, p := range dsKafkaDeniedProps {
				if key == p || (strings.HasSuffix(p, ".") && strings.HasPrefix(key, p)) {
					return dsRefuse("kcat -X %s is not allowed", key)
				}
			}
			return nil
		},
	},
	"mysql": {
		denyLong: []string{"host", "port", "socket", "user", "password", "protocol", "defaults-file",
			"defaults-extra-file", "defaults-group-suffix", "login-path", "pager", "plugin-dir",
			"default-auth", "bind-address", "enable-cleartext-plugin", "named-commands"},
		denyShort:  "hPSupG",
		valueShort: "eD",
		valueLong:  []string{"execute", "database"},
		stripLoose: true,
		checkValue: func(name, value string) error {
			if name == "-e" || name == "--execute" {
				return dsCheckMysqlSQL(value)
			}
			return nil
		},
	},
	"psql": {
		denyLong:   []string{"host", "port", "username", "file", "output", "log-file"},
		denyShort:  "hpUfoL",
		valueShort: "cdfvPoLFRT",
		valueLong: []string{"command", "dbname", "file", "set", "variable", "pset", "output",
			"log-file", "field-separator", "record-separator", "table-attr"},
		checkValue: func(name, value string) error {
			switch name {
			case "-c", "--command":
				return dsCheckPsqlCommand(value)
			case "-d", "--dbname":
				return dsCheckPsqlConninfo(value)
			}
			return nil
		},
		checkPositional: dsCheckPsqlConninfo,
	},
	"sqlcmd": {
		denyLong:   []string{"server", "user-name", "password", "authentication-method", "dsn", "input-file"},
		denyShort:  "SUPDi",
		valueShort: "dQqiosvhwtlyY",
		valueLong:  []string{"query", "initial-query"},
		checkValue: func(name, value string) error {
			if name == "-Q" || name == "-q" || name == "--query" || name == "--initial-query" {
				return dsCheckSqlcmdSQL(value)
			}
			return nil
		},
	},
	"clickhouse": {
		denyLong: []string{"host", "port", "user", "password", "config-file", "config", "connection",
			"ssh-key-file", "ssh-key-passphrase", "jwt", "queries-file"},
		denyShort:  "huCcp",
		valueShort: "dqf",
		valueLong:  []string{"query", "database", "format"},
		checkValue: func(name, value string) error {
			if name == "-q" || name == "--query" {
				return dsCheckLocalFileSQL(value)
			}
			return nil
		},
		checkPositional: func(word string) error {
			if strings.Contains(word, "://") {
				return dsRefuse("a connection string is not allowed")
			}
			return nil
		},
	},
	"argocd": {
		// Global options that pick the server, the token, a config file or
		// context holding other servers and tokens, a path or headers on the
		// requests, plain-text transport, client certificates, or a direct
		// Kubernetes / port-forward connection instead of the server.
		denyLong: []string{"server", "auth-token", "config", "argocd-context", "grpc-web-root-path", "header",
			"plaintext", "client-crt", "client-crt-key", "server-crt", "core", "kube-context",
			"port-forward", "port-forward-namespace", "server-name"},
		denyShort: "H",
		exactLong: true,
	},
}

// dsArgoCDSubcommands are the argocd subcommands a command may start with.
// Left out: login (names the server as an argument), admin (talks to
// Kubernetes directly, like --core), context, relogin, logout, configure and
// completion (local config), and any other word, which argocd would run as an
// `argocd-<word>` plugin from PATH.
var dsArgoCDSubcommands = []string{"account", "app", "appset", "cert", "cluster", "gpg", "help", "proj", "project", "repo", "repocreds", "version"}

// dsBinaries maps a relay module to the clients its commands may start
// with. The value is the spec key in dsCLISpecs ("" = curl / shim).
var dsBinaries = map[string]map[string]string{
	"rabbitmq":   {"rabbitmqadmin": "rabbitmqadmin", "rabbitmq-api": "", "curl": ""},
	"redis":      {"redis-cli": "redis-cli"},
	"kafka":      {"kcat": "kcat"},
	"mysql":      {"mysql": "mysql", "mariadb": "mysql"},
	"postgres":   {"psql": "psql"},
	"mssql":      {"sqlcmd": "sqlcmd"},
	"clickhouse": {"clickhouse-client": "clickhouse", "clickhouse": "clickhouse"},
	"argocd":     {"argocd": "argocd"},
}

// checkDatastoreCommand vets a full datastore command (before our connection
// options are added) for the given module: rabbitmq, redis, kafka, mysql,
// postgres, mssql, clickhouse or argocd. The command must start with one of the
// module's clients, may be piped only into read-only filters, and may not
// carry connection options, environment variables or shell operators.
func checkDatastoreCommand(module, cmd string) error {
	binaries, ok := dsBinaries[module]
	if !ok {
		return fmt.Errorf("datastore command guard: unknown module %q", module)
	}
	stages, err := dsSplitPipeline(strings.TrimSpace(cmd))
	if err != nil {
		return err
	}
	for _, stage := range stages {
		for _, w := range stage {
			if dsSecretPath.MatchString(w.value) {
				return dsRefuse("reading the pod's environment or secrets is not allowed (%q)", w.value)
			}
		}
	}
	for _, stage := range stages[1:] {
		if err := dsCheckFilterStage(stage); err != nil {
			return err
		}
	}

	argv := stages[0]
	bin := argv[0].value
	spec, ok := binaries[bin]
	if !ok || argv[0].expands {
		names := make([]string, 0, len(binaries))
		for name := range binaries {
			names = append(names, name)
		}
		sort.Strings(names)
		return dsRefuse("a %s command must start with one of %v, not %q", module, names, bin)
	}
	args := argv[1:]
	lead := bin
	if bin == "clickhouse" {
		if len(args) == 0 || args[0].value != "client" {
			return dsRefuse("only `clickhouse client` is allowed")
		}
		args = args[1:]
		lead = "clickhouse client"
	}
	if bin == "argocd" && len(args) > 0 {
		// cobra may read a word after an option as that option's value, so
		// the subcommand is known only when it comes first.
		if strings.HasPrefix(args[0].value, "-") {
			return dsRefuse("put the argocd subcommand first, e.g. `argocd app list --grpc-web`")
		}
		if !slices.Contains(dsArgoCDSubcommands, args[0].value) {
			return dsRefuse("argocd %s is not allowed (allowed: %s)", args[0].value, strings.Join(dsArgoCDSubcommands, ", "))
		}
	}
	if raw := strings.TrimSpace(cmd); raw != lead && !strings.HasPrefix(raw, lead+" ") {
		return dsRefuse("start the command with `%s` followed by a single space", lead)
	}
	switch bin {
	case "curl":
		return dsCheckRabbitmqCurlArgs(args, true)
	case "rabbitmq-api":
		// `rabbitmq-api METHOD /path [curl options]`: the rewrite builds the
		// URL, so the trailing options may not add one.
		if len(args) < 2 {
			return dsRefuse("expected `rabbitmq-api METHOD /path [curl options]`")
		}
		for _, w := range args[:2] {
			if w.expands {
				return dsRefuse("environment variables and $ expansions are not allowed (%q)", w.value)
			}
		}
		return dsCheckRabbitmqCurlArgs(args[2:], false)
	}
	for _, w := range args {
		if w.expands {
			return dsRefuse("environment variables and $ expansions are not allowed (%q)", w.value)
		}
	}
	return dsCLISpecs[spec].check(bin, args)
}

func (s dsCLISpec) check(bin string, args []dsWord) error {
	endOfOptions := false
	for i := 0; i < len(args); i++ {
		v := args[i].value
		if endOfOptions || len(v) < 2 || v[0] != '-' {
			if s.checkPositional != nil {
				if err := s.checkPositional(v); err != nil {
					return err
				}
			}
			continue
		}
		if v == "--" {
			endOfOptions = true
			continue
		}
		if strings.HasPrefix(v, "--") {
			name, value, hasValue := strings.Cut(v[2:], "=")
			name = strings.ReplaceAll(name, "_", "-")
			if s.stripLoose {
				for strings.HasPrefix(name, "loose-") {
					name = strings.TrimPrefix(name, "loose-")
				}
			}
			if name == "" {
				continue
			}
			for _, denied := range s.denyLong {
				if denied == name || (!s.exactLong && strings.HasPrefix(denied, name)) {
					return dsRefuse("%s option --%s is not allowed", bin, name)
				}
			}
			for _, long := range s.valueLong {
				if !strings.HasPrefix(long, name) {
					continue
				}
				if !hasValue {
					if i+1 >= len(args) {
						break
					}
					i++
					value = args[i].value
				}
				if s.checkValue != nil {
					if err := s.checkValue("--"+long, value); err != nil {
						return err
					}
				}
				break
			}
			continue
		}
		// A cluster of short options, e.g. `-vh` or `-hother`.
		cluster := v[1:]
		for j, c := range cluster {
			if strings.ContainsRune(s.denyShort, c) {
				return dsRefuse("%s option -%c is not allowed", bin, c)
			}
			if !strings.ContainsRune(s.valueShort, c) {
				continue
			}
			value := cluster[j+1:] // attached: `-hother`, and `-c=` whose value is "="
			if value == "" && i+1 < len(args) {
				i++
				value = args[i].value
			}
			if s.checkValue != nil {
				if err := s.checkValue("-"+string(c), value); err != nil {
					return err
				}
				// pflag (go-sqlcmd) reads `-Q=x` as x.
				if v := strings.TrimPrefix(value, "="); v != value && v != "" {
					if err := s.checkValue("-"+string(c), v); err != nil {
						return err
					}
				}
			}
			break
		}
	}
	return nil
}

// dsRabbitmqCurlURL is the only URL a RabbitMQ curl may call: the broker's
// management API, by the host and port variables from the mounted secret.
var dsRabbitmqCurlURL = regexp.MustCompile(`^https?://(\$RABBITMQ_HOST|\$\{RABBITMQ_HOST\}):` +
	`(\$RABBITMQ_PORT|\$\{RABBITMQ_PORT\}|\$RABBITMQ_MGMT_PORT|\$\{RABBITMQ_MGMT_PORT:-15672\})` +
	`(/[A-Za-z0-9\-._~/?&=#%@:+,\[\]]*)?$`)

// curl options a RabbitMQ management call may use. Everything else is
// refused: -u/--user, -K/--config, -L/--location, -x/--proxy, --resolve,
// --connect-to, --doh-url, --next, --url and the rest can each send the
// injected credentials somewhere other than the broker, and -v prints them.
var (
	dsCurlFlagsNoValue = map[string]bool{
		"-s": true, "--silent": true, "-S": true, "--show-error": true, "-f": true, "--fail": true,
		"--fail-with-body": true, "-i": true, "--include": true, "-I": true, "--head": true,
		"-G": true, "--get": true, "-k": true, "--insecure": true, "--compressed": true,
		"-g": true, "--globoff": true, "-N": true, "--no-buffer": true,
	}
	dsCurlFlagsValue = map[string]bool{
		"-X": true, "--request": true, "-H": true, "--header": true, "-d": true, "--data": true,
		"--data-raw": true, "--data-binary": true, "--data-urlencode": true, "--json": true,
		"-w": true, "--write-out": true, "-m": true, "--max-time": true, "--connect-timeout": true,
		"-o": true, "--output": true, "-A": true, "--user-agent": true,
	}
)

// dsCheckCurlValue refuses option values that make curl read a local file
// (`-d @file`, `-H @file`, `-w @file`, `--data-urlencode name@file`): the
// pod's environment and service account token are files too.
func dsCheckCurlValue(flag string, w dsWord) error {
	if w.expands {
		return dsRefuse("environment variables and $ expansions are not allowed (%q)", w.value)
	}
	switch flag {
	case "--data-urlencode":
		if strings.Contains(w.value, "@") {
			return dsRefuse("curl %s may not read a file", flag)
		}
	case "-d", "--data", "--data-binary", "--json", "-H", "--header", "-w", "--write-out":
		if strings.HasPrefix(w.value, "@") {
			return dsRefuse("curl %s may not read a file", flag)
		}
	}
	return nil
}

// dsCheckRabbitmqCurlArgs vets curl's arguments. With allowURL, every
// non-option word must be the broker's management URL (and there must be
// one); without it (rabbitmq-api, which builds the URL itself) none may
// appear.
func dsCheckRabbitmqCurlArgs(args []dsWord, allowURL bool) error {
	urls := 0
	for i := 0; i < len(args); i++ {
		w := args[i]
		v := w.value
		if len(v) < 2 || v[0] != '-' {
			if !allowURL {
				return dsRefuse("rabbitmq-api builds the URL itself; extra arguments are not allowed")
			}
			if !dsRabbitmqCurlURL.MatchString(v) {
				return dsRefuse("curl may only call http://$RABBITMQ_HOST:$RABBITMQ_PORT/...")
			}
			urls++
			continue
		}
		if w.expands {
			return dsRefuse("environment variables and $ expansions are not allowed (%q)", v)
		}
		if strings.HasPrefix(v, "--") {
			name, value, hasValue := strings.Cut(v, "=")
			switch {
			case dsCurlFlagsNoValue[name] && !hasValue:
			case dsCurlFlagsValue[name]:
				vw := dsWord{value: value}
				if !hasValue {
					if i+1 >= len(args) {
						return dsRefuse("curl option %s needs a value", name)
					}
					i++
					vw = args[i]
				}
				if err := dsCheckCurlValue(name, vw); err != nil {
					return err
				}
			default:
				return dsRefuse("curl option %s is not allowed", name)
			}
			continue
		}
		cluster := v[1:]
		for j, c := range cluster {
			flag := "-" + string(c)
			if dsCurlFlagsNoValue[flag] {
				continue
			}
			if !dsCurlFlagsValue[flag] {
				return dsRefuse("curl option %s is not allowed", flag)
			}
			vw := dsWord{value: cluster[j+1:]}
			if j == len(cluster)-1 {
				if i+1 >= len(args) {
					return dsRefuse("curl option %s needs a value", flag)
				}
				i++
				vw = args[i]
			}
			if err := dsCheckCurlValue(flag, vw); err != nil {
				return err
			}
			break
		}
	}
	if allowURL && urls == 0 {
		return dsRefuse("curl needs the management API URL http://$RABBITMQ_HOST:$RABBITMQ_PORT/...")
	}
	return nil
}

// checkEmbeddedSQL vets SQL that we place inside a client's query option
// ourselves (`mariadb ... -e '<sql>'`, `psql -c '\copy (<sql>) ...'`,
// `sqlcmd ... -Q '<sql>'`). Callers single-quote the SQL for the shell; this
// checks what the client itself would do with it, including reading a local
// file (`LOAD DATA LOCAL INFILE`, `FROM INFILE`). client is mysql, psql-copy,
// psql, sqlcmd, clickhouse or sqlplus.
func checkEmbeddedSQL(client, sql string) error {
	if dsSecretPath.MatchString(sql) {
		return dsRefuse("reading the pod's environment or secrets is not allowed")
	}
	switch client {
	case "mysql":
		return dsCheckMysqlSQL(sql)
	case "psql-copy":
		if dsPsqlCopyProgram.MatchString(sql) {
			return dsRefuse("the query may not contain PROGRAM")
		}
	case "sqlcmd":
		return dsCheckSqlcmdSQL(sql)
	case "psql":
		return dsCheckPsqlCommand(sql)
	case "clickhouse":
		return dsCheckLocalFileSQL(sql)
	case "sqlplus":
	default:
		return errors.New("datastore command guard: unknown client " + client)
	}
	return nil
}
