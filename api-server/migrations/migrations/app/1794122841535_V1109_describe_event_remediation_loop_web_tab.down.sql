UPDATE public.feature
   SET description = 'Builds a fix plan for each alert after its investigation and posts it in the alert''s Slack thread, where each step can be run or declined; after a step runs, checks the result read-only and proposes what comes next. Every step still needs a person to run it. Costs AI calls per alert. Off means alerts are investigated as before, with no plan posted and no follow-up.'
 WHERE value = 'EVENT_REMEDIATION_LOOP';
