package api

import (
	"regexp"
	"strings"
)

// confirmingCheckBlockPattern matches the <confirming_check> block investigations were once asked to end with. They
// no longer are; a run started before that change may still write one, and it must not reach the stored report.
var confirmingCheckBlockPattern = regexp.MustCompile(`(?is)<confirming_check>(.*?)</confirming_check>`)

// stripConfirmingCheckBlock removes such a block before the investigation text is stored, synthesised or shown.
// No-op when absent.
func stripConfirmingCheckBlock(s string) string {
	return strings.TrimRight(confirmingCheckBlockPattern.ReplaceAllString(s, ""), " \t\r\n")
}
