import { answerFormatOf, promptToMarkdown, promptVariableNames, toolUsageNames, withAnswerFormat } from '@components/llm/agentPromptMarkdown';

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

describe('answer format', () => {
  it('reads the format from the Output Format section; none means Markdown', () => {
    expect(answerFormatOf('## Instructions\nHelp')).toBe('markdown');
    expect(answerFormatOf('## Output Format\nPlain text. Do not use Markdown formatting.')).toBe('text');
    expect(answerFormatOf('## Output Format\nA table of pods')).toBe('custom');
  });

  it('adds the section when missing and replaces it in place, outside code fences', () => {
    const added = withAnswerFormat('## Instructions\nHelp', 'json');
    expect(added).toBe(
      '## Instructions\nHelp\n\n## Output Format\nRespond with one valid JSON object and nothing else. Do not wrap it in a code block.'
    );
    expect(answerFormatOf(added)).toBe('json');

    const md = '## Role\nX\n\n```\n## Output Format\nnot this\n```\n\n## Output Format\nA table\n\n## Examples\n**Question:** q';
    expect(withAnswerFormat(md, 'markdown')).toBe(
      '## Role\nX\n\n```\n## Output Format\nnot this\n```\n\n## Output Format\nMarkdown\n\n## Examples\n**Question:** q'
    );
  });
});

describe('promptVariableNames', () => {
  it('lists {{.name}} variables, not other template text', () => {
    expect(promptVariableNames('{{.account_id}} {{ .query }} {{ .Values.image.tag }} ${{ secrets.X }} {{.account_id}}')).toEqual([
      'account_id',
      'query',
    ]);
  });
});
