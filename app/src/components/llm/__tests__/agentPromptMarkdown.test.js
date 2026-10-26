import { promptToMarkdown, toolUsageNames } from '@components/llm/agentPromptMarkdown';

describe('promptToMarkdown', () => {
  it('converts the old wizard JSON into the Markdown headings', () => {
    const stored = JSON.stringify({
      role: 'You are an SRE helper',
      instructions: ['Check pods first.\nThen events.'],
      constraints: [''],
      tool_usage: { toolUsage: 'Prefer kubectl get.' },
      output_format: 'Markdown',
      examples:
        'Example 1:\nQuestion: why is it down?\nAnswer: OOMKilled\nExplanation: low limit\n\nExample 2:\nQuestion: list pods\nAnswer: kubectl get pods',
    });
    const { markdown, converted } = promptToMarkdown(stored);
    expect(converted).toBe(true);
    expect(markdown).toBe(
      [
        '## Role\nYou are an SRE helper',
        '## Instructions\nCheck pods first.\nThen events.\n\nPrefer kubectl get.',
        '## Output Format\nMarkdown',
        '## Examples\n**Question:** why is it down?\n**Answer:** OOMKilled\n**Explanation:** low limit\n---\n**Question:** list pods\n**Answer:** kubectl get pods',
      ].join('\n\n')
    );
  });

  it('keeps free-text examples as written', () => {
    const { markdown } = promptToMarkdown(JSON.stringify({ instructions: ['a'], examples: 'Always cite the pod name.' }));
    expect(markdown).toContain('## Examples\nAlways cite the pod name.');
  });

  it('writes per-tool usage and typed examples with answer steps', () => {
    const { markdown } = promptToMarkdown(
      JSON.stringify({
        instructions: ['a'],
        tool_usage: { kubectl_execute: ['use get', 'use describe'] },
        examples: [{ question: 'q', answer_steps: [{ tool: 'kubectl_execute', input: 'get pods' }], explanation: 'e' }],
      })
    );
    expect(markdown).toContain('## Tool Usage\n### kubectl_execute\nuse get\nuse describe');
    expect(markdown).toContain('**Question:** q\n**Answer Steps:**\n1. Tool: kubectl_execute\n   Input: get pods\n**Explanation:** e');
  });

  it('leaves plain text, broken JSON and Go templates as they are', () => {
    for (const text of ['You are a helper.', '{"role": ', '{{if .query}}x{{end}}', '']) {
      expect(promptToMarkdown(text)).toEqual({ markdown: text, converted: false });
    }
  });

  it('keeps JSON the Markdown format cannot hold exactly', () => {
    for (const prompt of [{ instructions: ['a'], variables: ['team'] }, { examples: [{ answer: 'answer without a question' }] }]) {
      const stored = JSON.stringify(prompt);
      expect(promptToMarkdown(stored)).toEqual({ markdown: stored, converted: false });
    }
  });
});

describe('toolUsageNames', () => {
  it('reads ### lines under Tool Usage only', () => {
    const md = '## Instructions\n### not_a_tool\n\n## Tool Usage\n### kubectl_execute\nuse get\n### loki_query\n\n## Examples\n### also_not';
    expect(toolUsageNames(md)).toEqual(['kubectl_execute', 'loki_query']);
    const fenced = '## Tool Usage\n### kubectl_execute\n```bash\n### not a tool\n## not a heading\n```\n### loki_query';
    expect(toolUsageNames(fenced)).toEqual(['kubectl_execute', 'loki_query']);
  });
});
