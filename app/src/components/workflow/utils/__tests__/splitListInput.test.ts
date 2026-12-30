import { splitListInput } from '../splitListInput';

describe('splitListInput', () => {
  it('splits pasted addresses on ; , and whitespace', () => {
    expect(splitListInput('a@x.com; b@x.com,c@x.com  d@x.com')).toEqual(['a@x.com', 'b@x.com', 'c@x.com', 'd@x.com']);
  });

  it('keeps a template expression with spaces whole', () => {
    expect(splitListInput('{{ Inputs.email_recipients }}')).toEqual(['{{ Inputs.email_recipients }}']);
  });

  it('keeps template expressions whole next to addresses', () => {
    expect(splitListInput('ops@x.com, {{ LoopItem.message.email }}; {% if a %}b@x.com{% endif %}')).toEqual([
      'ops@x.com',
      '{{ LoopItem.message.email }}',
      '{% if a %}b@x.com{% endif %}',
    ]);
  });

  it('keeps a lone brace inside an entry', () => {
    expect(splitListInput('a{b@x.com')).toEqual(['a{b@x.com']);
  });

  it('keeps every character of an unclosed template expression', () => {
    expect(splitListInput('{{ Inputs.email_recipients')).toEqual(['{{', 'Inputs.email_recipients']);
    expect(splitListInput('a{{b')).toEqual(['a{{b']);
  });

  it('returns nothing for blank input', () => {
    expect(splitListInput(' ;, ')).toEqual([]);
  });
});
