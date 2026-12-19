package diagnostics

import (
	"regexp"
	"strconv"
	"strings"
)

// Version status of one agent against the configured minimum for its type.
const (
	VersionOK           = "ok"
	VersionBelowMinimum = "below_minimum"
	// VersionNotReported: the agent never sent a version. Agents older than
	// version reporting land here, so it is shown, not hidden.
	VersionNotReported = "not_reported"
	// VersionUnknown: a version was sent but is not a release (e.g. "dev").
	VersionUnknown = "unknown"
	// VersionNoMinimum: no minimum is configured for this agent type.
	VersionNoMinimum = "no_minimum"
)

// Agent builds report versions in several shapes:
//
//	0.1.27            release
//	v0.1.4            release with a v prefix
//	0.1.31-rc-2       release candidate, older than 0.1.31
//	v0.1.4-18-g86cf821  git describe: 18 commits after v0.1.4 (optionally -dirty)
//	dev               local build
var versionPattern = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-(.+))?$`)
var gitDescribeSuffix = regexp.MustCompile(`^\d+-g[0-9a-f]+(-dirty)?$`)

type parsedVersion struct {
	core       [3]int
	prerelease bool
}

func parseVersion(v string) (parsedVersion, bool) {
	m := versionPattern.FindStringSubmatch(strings.TrimSpace(v))
	if m == nil {
		return parsedVersion{}, false
	}
	var p parsedVersion
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return parsedVersion{}, false
		}
		p.core[i] = n
	}
	// A git-describe suffix is a build after the tag, so it compares as the
	// tag itself. Any other suffix (rc, beta, ...) is a pre-release.
	p.prerelease = m[4] != "" && !gitDescribeSuffix.MatchString(m[4])
	return p, true
}

// less reports whether a sorts before b. A pre-release sorts before its release.
func (a parsedVersion) less(b parsedVersion) bool {
	for i := 0; i < 3; i++ {
		if a.core[i] != b.core[i] {
			return a.core[i] < b.core[i]
		}
	}
	return a.prerelease && !b.prerelease
}

// VersionStatus compares an agent's reported version with the minimum for its
// type. An unparseable minimum disables the check rather than flagging
// every agent.
func VersionStatus(version, minimum string) string {
	if strings.TrimSpace(minimum) == "" {
		return VersionNoMinimum
	}
	minV, ok := parseVersion(minimum)
	if !ok {
		return VersionNoMinimum
	}
	if strings.TrimSpace(version) == "" {
		return VersionNotReported
	}
	v, ok := parseVersion(version)
	if !ok {
		return VersionUnknown
	}
	if v.less(minV) {
		return VersionBelowMinimum
	}
	return VersionOK
}

// ParseMinimumVersions reads "k8s=0.1.27,proxy=0.1.4" into a per-type map.
// Agent types version independently, so one global minimum would be wrong.
func ParseMinimumVersions(raw string) map[string]string {
	out := map[string]string{}
	for _, part := range strings.Split(raw, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out
}
