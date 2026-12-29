-- #37948: messages queued in a conversation that was killed or stopped stayed QUEUED for good: only a COMPLETED or
-- FAILED conversation claims its next queued message. llm-server now ends them when NudgeBee closes the conversation;
-- this ends the ones left from before, in conversations idle for over a day (a person's recent Stop keeps its paused
-- queue). Same status, note and marker as llm-server's cancelQueuedMessages. Idempotent. The rows are found through
-- idx_llm_conversation_messages_polling (status first) and are few (about 100 on dev), so the lock window is short.
UPDATE llm_conversation_messages m
   SET status = 'TERMINATED',
       response = 'Not run: the conversation ended before it reached this message. Send it again to run it.',
       metadata = COALESCE(NULLIF(m.metadata, 'null'::jsonb), '{}'::jsonb) || jsonb_build_object('closed_reason', 'queue_cancelled'),
       updated_at = now()
  FROM llm_conversations c
 WHERE c.id = m.conversation_id
   AND m.status = 'QUEUED'
   AND c.status IN ('KILLED', 'TERMINATED')
   AND c.updated_at < now() - interval '1 day';
