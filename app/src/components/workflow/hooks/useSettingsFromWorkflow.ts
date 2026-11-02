import { useEffect } from 'react';
import type { WorkflowSettings, WorkflowStatus } from '@components/workflow/types';

interface WorkflowData {
  status?: WorkflowStatus;
  definition: {
    timeout?: string;
    inputs?: any[];
    output?: any;
    retry_policy?: { maximum_attempts?: number; maximum_interval?: string };
    llm_description?: string;
  };
  tags: Record<string, any>;
  description?: string;
  ai_invocable?: boolean;
  ai_auto_approve?: boolean;
}

// Keyed on the definition object: resyncs on load/reload/JSON apply, but a `{...prev, name}`
// patch (rename) must not overwrite settings applied since the last save with the stale definition.
export function useSettingsFromWorkflow(
  workflowData: WorkflowData | null,
  setWorkflowSettings: React.Dispatch<React.SetStateAction<WorkflowSettings>>
) {
  useEffect(() => {
    if (!workflowData?.definition) return;
    setWorkflowSettings((prev) => {
      return {
        timeout: workflowData.definition.timeout ?? prev.timeout,
        maxInterval: workflowData.definition.retry_policy?.maximum_interval ?? prev.maxInterval,
        retries: workflowData.definition.retry_policy?.maximum_attempts ?? prev.retries,
        inputs: workflowData.definition.inputs ?? prev.inputs,
        outputs: workflowData.definition.output ?? prev.outputs,
        tags: Object.entries(workflowData.tags || {}).map(([key, value]) => (value ? `${key}:${value}` : key)),
        status: workflowData.status ?? prev.status,
        description: workflowData.description ?? prev.description,
        // ai_invocable is a workflow field; the AI description/keywords live in
        // the definition alongside the rest of the settings above.
        aiInvocable: workflowData.ai_invocable ?? prev.aiInvocable,
        aiAutoApprove: workflowData.ai_auto_approve ?? prev.aiAutoApprove,
        llmDescription: workflowData.definition.llm_description ?? prev.llmDescription,
      };
    });
  }, [workflowData?.definition]);
}
