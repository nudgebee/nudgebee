package knowledge

// ProductDocsSource is the metadata source of NudgeBee's own product
// documentation, indexed into the same search as the account's knowledge.
const ProductDocsSource = "nudgebee_docs"

// ExcludeProductDocsFilter is a search metadata filter that leaves out the
// product documentation. Those pages match short alert labels generically and
// crowd out the account's own runbooks, so searches that look for the account's
// procedures use this filter.
func ExcludeProductDocsFilter() map[string]any {
	return map[string]any{"must_not": []any{map[string]any{"field": "source", "value": ProductDocsSource}}}
}
