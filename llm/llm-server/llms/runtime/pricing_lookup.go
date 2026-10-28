package runtime

import "strings"

// LookupPricing returns the "provider:model" price, else the same model's price from another
// provider (first by name, rows priced 0 skipped) so a gateway/custom integration is priced (#41245).
func LookupPricing(pricing map[string]ModelPricing, provider, model string) (ModelPricing, bool) {
	if p, ok := pricing[provider+":"+model]; ok {
		return p, true
	}
	var best ModelPricing
	bestProvider, found := "", false
	for key, p := range pricing {
		prov, mdl, ok := strings.Cut(key, ":")
		if !ok || mdl != model || prov == provider {
			continue
		}
		if p.CostPerMillionInput == 0 && p.CostPerMillionOutput == 0 {
			continue
		}
		if !found || prov < bestProvider {
			best, bestProvider, found = p, prov, true
		}
	}
	return best, found
}
