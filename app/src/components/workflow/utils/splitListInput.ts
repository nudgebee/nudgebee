// Splits text typed or pasted into a multi-value field on `;`, `,` and
// whitespace, keeping `{{ … }}` and `{% … %}` expressions (and any text
// directly attached to them) as one entry.
const ENTRY = /(?:\{\{[\s\S]*?\}\}|\{%[\s\S]*?%\}|[^;,\s])+/g;

export const splitListInput = (value: string): string[] => value.match(ENTRY) ?? [];
