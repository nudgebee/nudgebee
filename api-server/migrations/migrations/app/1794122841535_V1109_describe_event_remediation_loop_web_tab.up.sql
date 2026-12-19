-- The flag also changes the web app: the alert's Remediation tab drops its own fix buttons for the plan's steps (#43602).
UPDATE public.feature
   SET description = 'Builds a fix plan for each alert after its investigation. The plan replaces the fix buttons on the alert''s Remediation tab with steps you run or decline through an approval, and is posted in the alert''s Slack thread, where each step can be run or declined too. After a step runs, checks the result read-only and proposes what comes next. Every step still needs a person to approve it. Costs AI calls per alert. Off means alerts are investigated as before: no plan, no follow-up, and the Remediation tab keeps its own fix buttons.'
 WHERE value = 'EVENT_REMEDIATION_LOOP';
