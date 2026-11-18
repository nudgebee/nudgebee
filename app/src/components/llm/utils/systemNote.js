// The platform's own turns in a conversation (a planning turn, a follow-up check, the investigation summary)
// carry message_config.system_note: the one line shown for that turn instead of a person's message.
// message_config arrives as a JSON string or an already-parsed object.
function configOf(messageConfig) {
  if (typeof messageConfig !== 'string') return messageConfig && typeof messageConfig === 'object' ? messageConfig : null;
  try {
    const config = JSON.parse(messageConfig);
    return config && typeof config === 'object' ? config : null;
  } catch {
    return null;
  }
}

export function systemNoteOf(messageConfig) {
  const note = configOf(messageConfig)?.system_note;
  return typeof note === 'string' ? note.trim() : '';
}

const UUID = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

// An alert's conversation is archived once it grows past its size, and the next investigation starts a fresh one
// (#44529). That run's turns carry message_config.previous_conversation_id: the archived conversation, linked from
// the note so the earlier investigations stay one click away. '' when there is none.
export function previousConversationOf(messageConfig) {
  const id = configOf(messageConfig)?.previous_conversation_id;
  return typeof id === 'string' && UUID.test(id) ? id : '';
}

// "16:04" in the viewer's time zone, or '' for a missing or unreadable time.
export function noteTime(value) {
  if (!value) return '';
  const at = new Date(value);
  if (Number.isNaN(at.getTime())) return '';
  return at.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hour12: false });
}
