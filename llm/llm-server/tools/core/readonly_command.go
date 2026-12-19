package core

import (
	"strings"

	"github.com/google/shlex"
)

// readOnlyKubectlVerbs are the kubectl verbs that only observe. `rollout status` and `auth can-i` are
// handled separately because they are two words.
var readOnlyKubectlVerbs = map[string]bool{
	"get": true, "describe": true, "logs": true, "top": true,
	"explain": true, "version": true, "api-resources": true, "cluster-info": true,
}

// cloudReadOperation judges the operation token, never flag values (a whole-string regex read
// `aws ec2 terminate-instances --query "list "` as a read); outside aws the first known verb decides.
func cloudReadOperation(argv []string) bool {
	// Leading global flags are skipped ("aws --region r ec2 ..."); unknown ones are taken as boolean.
	rest := argv[1:]
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		if !strings.Contains(rest[0], "=") && cloudGlobalValueFlags[argv[0]][rest[0]] && len(rest) > 1 {
			rest = rest[1:]
		}
		rest = rest[1:]
	}
	var words []string
	for _, a := range rest {
		if strings.HasPrefix(a, "-") {
			break
		}
		words = append(words, strings.ToLower(a))
	}
	isRead := func(w string) bool {
		return w == "describe" || w == "list" || w == "show" || w == "ls" || w == "stat" ||
			strings.HasPrefix(w, "describe-") || strings.HasPrefix(w, "list-") || strings.HasPrefix(w, "get-") || strings.HasPrefix(w, "show-")
	}
	if argv[0] == "aws" {
		return len(words) >= 2 && words[1] != "ls" && words[1] != "stat" && isRead(words[1])
	}
	for _, w := range words {
		if isRead(w) {
			return true
		}
		if cloudWriteVerb(w) {
			return false
		}
	}
	return false
}

var cloudGlobalValueFlags = map[string]map[string]bool{
	"aws": {"--region": true, "--profile": true, "--output": true, "--query": true, "--endpoint-url": true, "--color": true,
		"--cli-read-timeout": true, "--cli-connect-timeout": true, "--ca-bundle": true},
	"gcloud": {"--project": true, "--account": true, "--configuration": true, "--format": true, "--verbosity": true,
		"--impersonate-service-account": true, "--billing-project": true, "--zone": true, "--region": true, "--flags-file": true},
	"az": {"--subscription": true, "--output": true, "-o": true, "--query": true},
}

// cloudWriteVerb matches the verbs gcloud, az and gsutil use for changes, so a read verb used as a
// resource name after one ("instances delete list") does not make the command a read.
func cloudWriteVerb(w string) bool {
	// Bare "run" is not here: it is gcloud's Cloud Run group ("gcloud run services describe").
	for _, p := range []string{"create", "delete", "update", "set", "add", "remove", "deploy", "start", "stop", "restart", "reset",
		"patch", "replace", "apply", "import", "export", "resize", "ssh", "scp", "cp", "mv", "rm", "rsync", "attach", "detach",
		"enable", "disable", "invoke", "execute", "run-command", "send", "put", "upload", "download", "rotate", "purge", "move", "rename", "assign", "grant", "revoke", "login", "logout", "configure"} {
		if w == p || strings.HasPrefix(w, p+"-") {
			return true
		}
	}
	return false
}

// IsReadOnlyCommand reports whether a kubectl, cloud CLI or helm command only observes state. It is
// deterministic on purpose: remediation uses it to reject read-only "fixes" and non-read verifies, and
// the SOP review uses it so a model's "read" label on a general-purpose capability never lets a write
// run unattended. Anything it does not recognise is not read-only.
func IsReadOnlyCommand(command string) bool {
	fields := strings.Fields(command)
	if len(fields) < 2 {
		return false
	}
	switch fields[0] {
	case "kubectl":
		two := strings.Join(fields[1:min(3, len(fields))], " ")
		if fields[1] == "exec" {
			return ExecRemoteCommandIsReadOnly(fields)
		}
		return readOnlyKubectlVerbs[fields[1]] ||
			strings.HasPrefix(two, "rollout status") || strings.HasPrefix(two, "auth can-i")
	case "aws", "az", "gcloud", "gsutil":
		if strings.Contains(command, "ssm send-command") {
			return SSMPayloadIsReadOnly(command)
		}
		argv, err := shlex.Split(command)
		return err == nil && len(argv) > 1 && cloudReadOperation(argv)
	case "helm":
		return fields[1] == "list" || fields[1] == "status" || fields[1] == "get" || fields[1] == "history"
	}
	return false
}
