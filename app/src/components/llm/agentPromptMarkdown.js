// Custom-agent instructions are Markdown, the format Claude Code, Codex and
// Antigravity agents use. Headings are optional; the ones below are read by
// the server (llm/llm-server/agents/core/prompt_parser.go,
// ParsePromptToNBAgentPrompt) into the same sections a built-in agent's prompt
// has. Older agents were saved as a JSON object; promptToMarkdown shows them
// in this format, and they are stored as Markdown once saved from the wizard.

export const NEW_AGENT_PROMPT_PLACEHOLDER = `## Role
You are a [role], responsible for [specific task].

## Instructions
[How the agent should work. Separate instructions with a blank line.]

## Constraints
[Rules the agent must follow.]

## Tool Usage
### [tool_name]
[When and how to use this tool.]

## Examples
**Question:** [Sample question]
**Answer:** [Sample answer]
---
**Question:** [Another question]
**Answer:** [Another answer]`;

const asList = (value) => (Array.isArray(value) ? value : typeof value === 'string' ? [value] : []).filter((v) => typeof v === 'string' && v.trim());

const section = (heading, body) => (body.trim() ? `## ${heading}\n${body.trim()}` : '');

const paragraphs = (list) => list.map((v) => v.trim()).join('\n\n');

// Examples saved as free text in the old wizard's "Question: / Answer:"
// format become real examples; any other text is kept as written.
const textExamples = (text) => {
  if (!/^\s*question\s*:/im.test(text)) {
    return text;
  }
  const blocks = [];
  let current = [];
  for (const raw of text.split('\n')) {
    const line = raw.trim();
    if (/^example\s*\d*\s*:?\s*$/i.test(line)) {
      continue;
    }
    const marker = line.match(/^(question|answer|explanation)\s*:\s*(.*)$/i);
    if (marker && marker[1].toLowerCase() === 'question' && current.length) {
      blocks.push(current.join('\n'));
      current = [];
    }
    if (marker) {
      const label = marker[1][0].toUpperCase() + marker[1].slice(1).toLowerCase();
      current.push(`**${label}:** ${marker[2]}`);
    } else if (line) {
      current.push(line);
    }
  }
  if (current.length) {
    blocks.push(current.join('\n'));
  }
  return blocks.join('\n---\n');
};

const typedExample = (ex) => {
  const lines = [`**Question:** ${ex.question}`];
  if (ex.answer) {
    lines.push(`**Answer:** ${ex.answer}`);
  }
  if (Array.isArray(ex.answer_steps) && ex.answer_steps.length) {
    lines.push('**Answer Steps:**');
    ex.answer_steps.forEach((step, i) => {
      lines.push(`${i + 1}. Tool: ${step.tool || ''}`);
      if (step.input) {
        lines.push(`   Input: ${step.input}`);
      }
      if (step.explanation) {
        lines.push(`   Explanation: ${step.explanation}`);
      }
    });
  }
  if (ex.explanation) {
    lines.push(`**Explanation:** ${ex.explanation}`);
  }
  return lines.join('\n');
};

// A stored JSON prompt the Markdown format cannot hold exactly: declared
// template variables, or an example without a question (the Examples
// heading only reads blocks that have one). Such an agent is shown as its
// JSON and keeps it.
const needsJson = (prompt) =>
  (Array.isArray(prompt.variables) && prompt.variables.length > 0) ||
  (Array.isArray(prompt.examples) && prompt.examples.some((ex) => ex && typeof ex === 'object' && !ex.question));

// Returns the text the wizard shows for a stored system_prompt, and whether
// it was converted from the older JSON format.
export const promptToMarkdown = (systemPrompt) => {
  const text = systemPrompt || '';
  let prompt = null;
  if (/^\s*\{(?!\{)/.test(text)) {
    try {
      prompt = JSON.parse(text);
    } catch {
      prompt = null;
    }
  }
  if (!prompt || typeof prompt !== 'object' || Array.isArray(prompt) || needsJson(prompt)) {
    return { markdown: text, converted: false };
  }

  // The old wizard's free-text tool usage ({toolUsage: "..."} or a string)
  // has always been read as one more instruction.
  const toolUsage = prompt.tool_usage;
  const generalUsage = typeof toolUsage === 'string' ? [toolUsage] : asList(toolUsage?.toolUsage);
  const perTool =
    toolUsage && typeof toolUsage === 'object' && !Array.isArray(toolUsage)
      ? Object.entries(toolUsage).filter(([tool, usage]) => tool !== 'toolUsage' && Array.isArray(usage))
      : [];

  let examples = '';
  if (typeof prompt.examples === 'string') {
    examples = textExamples(prompt.examples);
  } else if (Array.isArray(prompt.examples)) {
    examples = prompt.examples
      .map((ex) => (typeof ex === 'string' ? textExamples(ex) : ex && typeof ex === 'object' ? typedExample(ex) : ''))
      .filter(Boolean)
      .join('\n---\n');
  }

  const rag = prompt.rag && typeof prompt.rag === 'object' && prompt.rag.module ? prompt.rag : null;

  const markdown = [
    section('Role', typeof prompt.role === 'string' ? prompt.role : ''),
    section('Instructions', paragraphs([...asList(prompt.instructions), ...generalUsage])),
    section('Constraints', paragraphs(asList(prompt.constraints))),
    section('Tool Usage', perTool.map(([tool, usage]) => [`### ${tool}`, ...asList(usage)].join('\n')).join('\n\n')),
    section('Output Format', typeof prompt.output_format === 'string' ? prompt.output_format : ''),
    section('Examples', examples),
    section('Schema', paragraphs(asList(prompt.schema))),
    rag
      ? section(
          'RAG Configuration',
          [
            ['Module', rag.module],
            ['Format', rag.format],
            ['QuestionKey', rag.question_key],
            ['AnswerKey', rag.answer_key],
            ['ExplanationKey', rag.explanation_key],
            ['Records', rag.records],
          ]
            .filter(([, v]) => v !== undefined && v !== '')
            .map(([k, v]) => `- ${k}: ${v}`)
            .join('\n')
        )
      : '',
  ]
    .filter(Boolean)
    .join('\n\n');

  return { markdown, converted: true };
};

// Tools a prompt gives usage for: the "### name" lines under "## Tool Usage",
// outside code fences (as the server reads them).
export const toolUsageNames = (markdown) => {
  const names = [];
  let inToolUsage = false;
  let inFence = false;
  for (const line of (markdown || '').replace(/\r\n/g, '\n').split('\n')) {
    const trimmed = line.trim();
    if (trimmed.startsWith('```') || trimmed.startsWith('~~~')) {
      inFence = !inFence;
    }
    if (inFence) {
      continue;
    }
    if (line.startsWith('## ')) {
      inToolUsage = line.slice(3).trim().toLowerCase() === 'tool usage';
    } else if (inToolUsage && line.startsWith('### ') && line.slice(4).trim()) {
      names.push(line.slice(4).trim());
    }
  }
  return names;
};

// The variables a custom prompt can use; the server fills them in on every run
// (custom_agent.go customPromptBuiltinVariables) and leaves any other
// {{ … }} as written.
export const PROMPT_VARIABLES = [
  { name: 'account_id', description: 'the account the run is for' },
  { name: 'user_id', description: 'the user who asked' },
  { name: 'query', description: 'the question, or the request another agent handed over' },
  { name: 'conversation_id', description: 'the conversation' },
];

const VARIABLE_RE = /\{\{-?\s*\.([A-Za-z_][A-Za-z0-9_]*)\s*-?\}\}/g;

// The {{.name}} variables a prompt uses.
export const promptVariableNames = (markdown) => [...new Set([...(markdown || '').matchAll(VARIABLE_RE)].map((m) => m[1]))];

// Answer formats offered in the form. Each writes its text as the prompt's
// "## Output Format" section, which is where the server reads the format
// from; a prompt without one answers in Markdown.
export const ANSWER_FORMATS = [
  { value: 'markdown', label: 'Markdown', text: 'Markdown' },
  { value: 'json', label: 'JSON', text: 'Respond with one valid JSON object and nothing else. Do not wrap it in a code block.' },
  { value: 'text', label: 'Plain text', text: 'Plain text. Do not use Markdown formatting.' },
];

const isFence = (line) => /^\s*(```|~~~)/.test(line);

// Splits a prompt around its "## Output Format" section (outside code
// fences): the lines before it, the section's body, and the lines after it.
const splitOutputFormat = (markdown) => {
  const lines = (markdown || '').replace(/\r\n/g, '\n').split('\n');
  let inFence = false;
  let start = -1;
  let end = lines.length;
  lines.forEach((line, i) => {
    if (isFence(line)) {
      inFence = !inFence;
    }
    if (inFence || !line.startsWith('## ')) {
      return;
    }
    if (start === -1 && line.slice(3).trim().toLowerCase() === 'output format') {
      start = i;
    } else if (start !== -1 && i > start && end === lines.length) {
      end = i;
    }
  });
  if (start === -1) {
    return null;
  }
  return {
    before: lines.slice(0, start),
    body: lines
      .slice(start + 1, end)
      .join('\n')
      .trim(),
    after: lines.slice(end),
  };
};

// Which answer format a prompt asks for: one of ANSWER_FORMATS' values,
// 'markdown' when it has no Output Format section (the server default), or
// 'custom' for text of the author's own.
export const answerFormatOf = (markdown) => {
  const parts = splitOutputFormat(markdown);
  if (!parts || !parts.body) {
    return 'markdown';
  }
  return ANSWER_FORMATS.find((f) => f.text === parts.body)?.value || 'custom';
};

// Sets the prompt's Output Format section to the given format's text, adding
// the section at the end when there is none.
export const withAnswerFormat = (markdown, value) => {
  const format = ANSWER_FORMATS.find((f) => f.value === value);
  if (!format) {
    return markdown;
  }
  const parts = splitOutputFormat(markdown);
  if (!parts) {
    const base = (markdown || '').trimEnd();
    return `${base}${base ? '\n\n' : ''}## Output Format\n${format.text}`;
  }
  const after = parts.after.length ? ['', ...parts.after] : [];
  return [...parts.before, '## Output Format', format.text, ...after].join('\n');
};
