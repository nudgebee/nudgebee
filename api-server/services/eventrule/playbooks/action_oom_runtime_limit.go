package playbooks

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// Most language runtimes do not size their heap from the container's memory limit,
// or are told to size it by a setting someone wrote by hand. A heap cap at or above
// the container limit means the runtime never collects before the kernel kills it;
// a cap below it means the kill was memory the runtime could not free. Either way
// it is the first thing to know about an OOM kill, and it is in the pod spec.
//
// Only settings literally present in the container's env, command or args are read.
// The language is never guessed: a Python process has no such setting, and a JVM
// without -Xmx sizes itself from the container limit, so "no setting found" is not
// a finding and produces nothing.

const (
	mib = 1024 * 1024

	// Above these shares of the container limit the cap leaves too little room
	// for what the runtime keeps outside its heap (JVM metaspace, threads and
	// direct buffers; V8's young generation and buffers; Go's stacks and
	// runtime metadata).
	jvmTightPct  = 85
	nodeTightPct = 90
	goTightPct   = 95
	dotnetTight  = 90
)

// runtimeHeapSetting is one runtime memory setting found on the container.
type runtimeHeapSetting struct {
	Runtime string // "Go", "JVM", "Node.js", ".NET"
	Source  string // e.g. "GOMEMLIMIT=450MiB", "-Xmx1g in JAVA_TOOL_OPTIONS"
	// Bytes is the cap in bytes, or 0 when the setting is a share of the limit.
	Bytes float64
	// Pct is the cap as a share of the container limit, when known.
	Pct      float64
	TightPct float64
	// Unread is set when the value comes from a ConfigMap or Secret reference.
	Unread string
}

// runtimeHeapLimitRowsAndInsights compares each runtime memory setting on the
// container with its memory limit. limitBytes <= 0 means the container has no
// limit, in which case only the settings are listed.
func runtimeHeapLimitRowsAndInsights(container map[string]any, limitBytes float64) ([][]any, []PlaybookActionResponseInsight) {
	settings := runtimeHeapSettings(container)
	rows := [][]any{}
	insights := []PlaybookActionResponseInsight{}
	for _, s := range settings {
		if s.Unread != "" {
			rows = append(rows, []any{s.Runtime + " memory cap", fmt.Sprintf("%s (value set from %s; not read)", s.Source, s.Unread)})
			continue
		}
		pct := s.Pct
		if s.Bytes > 0 && limitBytes > 0 {
			pct = s.Bytes / limitBytes * 100
		}
		// Decided on the figure as printed, so the percentage and the severity
		// beside it cannot disagree (99.6% must not print as "100%" under a MEDIUM).
		pct = math.Round(pct)
		if limitBytes <= 0 || pct <= 0 {
			rows = append(rows, []any{s.Runtime + " memory cap", s.Source})
			continue
		}
		rows = append(rows, []any{s.Runtime + " memory cap", fmt.Sprintf("%s (%.0f%% of the container limit)", s.Source, pct)})
		switch {
		case pct >= 100:
			insights = append(insights, PlaybookActionResponseInsight{
				Message: fmt.Sprintf("%s is %.0f%% of the container's memory limit: the %s runtime is allowed to grow past the limit, so it does not collect or fail on its own before the kernel kills the container. Set it below the limit.",
					s.Source, pct, s.Runtime),
				Severity: "HIGH",
			})
		case pct >= s.TightPct:
			insights = append(insights, PlaybookActionResponseInsight{
				Message: fmt.Sprintf("%s is %.0f%% of the container's memory limit, leaving little room for the memory the %s runtime uses outside what this setting caps. That memory can push the container over the limit while the capped part is still under it.",
					s.Source, pct, s.Runtime),
				Severity: "MEDIUM",
			})
		default:
			insights = append(insights, PlaybookActionResponseInsight{
				Message: fmt.Sprintf("%s holds the %s runtime's memory to %.0f%% of the container's memory limit. With that cap below the limit, this kill means memory the runtime could not free (live data that outgrew the cap) or memory outside what the setting caps, not garbage it had not yet collected.",
					s.Source, s.Runtime, pct),
				Severity: "INFO",
			})
		}
	}
	return rows, insights
}

func runtimeHeapSettings(container map[string]any) []runtimeHeapSetting {
	env := containerEnv(container)
	settings := []runtimeHeapSetting{}

	if v, ok := env["GOMEMLIMIT"]; ok {
		s := runtimeHeapSetting{Runtime: "Go", Source: envSource("GOMEMLIMIT", v), TightPct: goTightPct, Unread: v.from}
		if v.from == "" {
			b, ok := parseGoMemLimit(v.value)
			if !ok {
				s = runtimeHeapSetting{}
			} else {
				s.Bytes = b
			}
		}
		if s.Runtime != "" {
			settings = append(settings, s)
		}
	}

	// The JVM reads options in this order, a later one overriding an earlier:
	// JAVA_TOOL_OPTIONS and JDK_JAVA_OPTIONS are prepended to the command line, and
	// _JAVA_OPTIONS is appended after it. JAVA_OPTS is not read by the JVM at all,
	// only by launch scripts that may or may not pass it on, so it is not used.
	// An -Xmx anywhere takes precedence over MaxRAMPercentage.
	command := strings.Join(containerArgs(container), " ")
	jvmSources := []struct{ where, text string }{}
	for _, key := range []string{"JAVA_TOOL_OPTIONS", "JDK_JAVA_OPTIONS", "", "_JAVA_OPTIONS"} {
		if key == "" {
			jvmSources = append(jvmSources, struct{ where, text string }{"the command", command})
			continue
		}
		if v, ok := env[key]; ok {
			if v.from != "" {
				settings = append(settings, runtimeHeapSetting{Runtime: "JVM", Source: key, Unread: v.from})
				continue
			}
			jvmSources = append(jvmSources, struct{ where, text string }{key, v.value})
		}
	}
	var xmx, ramPct *runtimeHeapSetting
	for _, src := range jvmSources {
		for _, m := range xmxFlag.FindAllStringSubmatch(src.text, -1) {
			if b, ok := parseJavaSize(m[1]); ok {
				xmx = &runtimeHeapSetting{Runtime: "JVM", Source: fmt.Sprintf("-Xmx%s in %s", m[1], src.where), Bytes: b, TightPct: jvmTightPct}
			}
		}
		for _, m := range maxRAMPctFlag.FindAllStringSubmatch(src.text, -1) {
			if p, err := strconv.ParseFloat(m[1], 64); err == nil {
				ramPct = &runtimeHeapSetting{Runtime: "JVM", Source: fmt.Sprintf("-XX:MaxRAMPercentage=%s in %s", m[1], src.where), Pct: p, TightPct: jvmTightPct}
			}
		}
	}
	if xmx != nil {
		settings = append(settings, *xmx)
	} else if ramPct != nil {
		settings = append(settings, *ramPct)
	}

	// A flag on the command line overrides the same flag in NODE_OPTIONS.
	nodeSources := []struct{ where, text string }{}
	if v, ok := env["NODE_OPTIONS"]; ok {
		if v.from != "" {
			settings = append(settings, runtimeHeapSetting{Runtime: "Node.js", Source: "NODE_OPTIONS", Unread: v.from})
		} else {
			nodeSources = append(nodeSources, struct{ where, text string }{"NODE_OPTIONS", v.value})
		}
	}
	nodeSources = append(nodeSources, struct{ where, text string }{"the command", command})
	var node *runtimeHeapSetting
	for _, src := range nodeSources {
		for _, m := range maxOldSpaceFlag.FindAllStringSubmatch(src.text, -1) {
			if mb, err := strconv.ParseFloat(m[1], 64); err == nil && mb > 0 {
				node = &runtimeHeapSetting{Runtime: "Node.js", Source: fmt.Sprintf("--max-old-space-size=%s in %s", m[1], src.where), Bytes: mb * mib, TightPct: nodeTightPct}
			}
		}
	}
	if node != nil {
		settings = append(settings, *node)
	}

	// .NET reads these as hexadecimal.
	if v, ok := env["DOTNET_GCHeapHardLimit"]; ok {
		s := runtimeHeapSetting{Runtime: ".NET", Source: envSource("DOTNET_GCHeapHardLimit", v), TightPct: dotnetTight, Unread: v.from}
		if v.from == "" {
			if b, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(v.value), "0x"), 16, 64); err == nil && b > 0 {
				s.Bytes = float64(b)
			} else {
				s = runtimeHeapSetting{}
			}
		}
		if s.Runtime != "" {
			settings = append(settings, s)
		}
	} else if v, ok := env["DOTNET_GCHeapHardLimitPercent"]; ok {
		s := runtimeHeapSetting{Runtime: ".NET", Source: envSource("DOTNET_GCHeapHardLimitPercent", v), TightPct: dotnetTight, Unread: v.from}
		if v.from == "" {
			if p, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(v.value), "0x"), 16, 64); err == nil && p > 0 {
				s.Pct = float64(p)
			} else {
				s = runtimeHeapSetting{}
			}
		}
		if s.Runtime != "" {
			settings = append(settings, s)
		}
	}
	return settings
}

var (
	xmxFlag         = regexp.MustCompile(`(?:^|\s)-Xmx(\d+[kKmMgGtT]?)\b`)
	maxRAMPctFlag   = regexp.MustCompile(`(?:^|\s)-XX:MaxRAMPercentage=(\d+(?:\.\d+)?)`)
	maxOldSpaceFlag = regexp.MustCompile(`--max-old-space-size[= ](\d+)`)
	goMemLimit      = regexp.MustCompile(`^(\d+)(B|KiB|MiB|GiB|TiB)?$`)
)

// parseGoMemLimit reads GOMEMLIMIT's format: a byte count with an optional
// binary-unit suffix. "off" disables the limit.
func parseGoMemLimit(v string) (float64, bool) {
	m := goMemLimit.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	mult := map[string]float64{"": 1, "B": 1, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40}[m[2]]
	// math.MaxInt64, the runtime's own default, is how manifests spell "no limit".
	if n*mult >= 1<<62 {
		return 0, false
	}
	return n * mult, true
}

// parseJavaSize reads -Xmx's format: a byte count with an optional k/m/g/t
// suffix (binary multiples, either case).
func parseJavaSize(v string) (float64, bool) {
	if v == "" {
		return 0, false
	}
	mult := 1.0
	switch strings.ToLower(v[len(v)-1:]) {
	case "k":
		mult = 1 << 10
	case "m":
		mult = 1 << 20
	case "g":
		mult = 1 << 30
	case "t":
		mult = 1 << 40
	}
	if mult != 1 {
		v = v[:len(v)-1]
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n * mult, true
}

type envValue struct {
	value string
	from  string // "a ConfigMap", "a Secret" or "a reference" when not literal
}

// containerEnv reads the container's env list. Values set through valueFrom
// carry no value in the spec; they are recorded with where they come from so the
// card can say it could not read them rather than miss them. envFrom (a whole
// ConfigMap or Secret) names no keys and is not visible here.
func containerEnv(container map[string]any) map[string]envValue {
	out := map[string]envValue{}
	list, _ := container["env"].([]any)
	for _, item := range list {
		e, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name, _ := e["name"].(string)
		if name == "" {
			continue
		}
		if ref := getMapField(e, "value_from", "valueFrom"); ref != nil {
			from := "a reference"
			if getMapField(ref, "config_map_key_ref", "configMapKeyRef") != nil {
				from = "a ConfigMap"
			} else if getMapField(ref, "secret_key_ref", "secretKeyRef") != nil {
				from = "a Secret"
			}
			out[name] = envValue{from: from}
			continue
		}
		value, _ := e["value"].(string)
		out[name] = envValue{value: value}
	}
	return out
}

// envSource is how a setting is named on the card: NAME=value, or just NAME when
// the value comes from a reference and is not in the spec.
func envSource(name string, v envValue) string {
	if v.from != "" {
		return name
	}
	return name + "=" + v.value
}

func containerArgs(container map[string]any) []string {
	out := []string{}
	for _, key := range []string{"command", "args"} {
		list, _ := container[key].([]any)
		for _, item := range list {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}
