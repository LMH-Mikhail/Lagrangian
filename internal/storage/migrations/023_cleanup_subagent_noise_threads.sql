-- Remove previously ingested Antigravity internal subagent noise threads
-- ("工具执行" without any user input or task links). Child rows in agent_evidence
-- and agent_messages are removed automatically via ON DELETE CASCADE.
DELETE FROM agent_threads
WHERE source = 'antigravity'
  AND title = '工具执行'
  AND summary NOT LIKE '诉求:%'
  AND NOT EXISTS (
    SELECT 1 FROM agent_messages m
    WHERE m.thread_id = agent_threads.id AND m.role = 'user'
  )
  AND NOT EXISTS (
    SELECT 1 FROM task_agent_threads l
    WHERE l.thread_id = agent_threads.id
  );
