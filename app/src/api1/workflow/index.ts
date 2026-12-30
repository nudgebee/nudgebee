import { queryGraphQL } from '@lib/HttpService';
import { getBrandTitle, whenBrandingReady } from '@hooks/useTenantBranding';
import type {
  WorkflowCreateRequest,
  WorkflowTriggerRequest,
  WorkflowUpdateRequest,
  WorkflowDryRunRequest,
  CheckTriggerMatchRequest,
  WorkflowRetriggerRequest,
  WorkflowCancelRequest,
  WorkflowCompleteApprovalRequest,
  WorkflowValidateRequest,
  AccountExecutionListRequest,
  ApprovalSkip,
  ApprovalSkipCheck,
  ExecutionAggregateRequest,
} from './types';

export const GET_WORKFLOW_BY_ID = `
query GetWorkflowById($accountId:String!, $workflowId:String!) {
  workflow_get(request: {account_id: $accountId, id: $workflowId}) {
    definition {
      output
      timeout
      version
      llm_description
      inputs {
        default
        description
        id
        type
      }
      tasks {
        depends_on
        id
        if
        matrix
        outputs
        params
        timeout
        type
        hooks {
          always {
            params
            type
          }
          failure {
            params
            type
          }
          success {
            params
            type
          }
        }
        failure_policy {
          action
          retry {
            backoff_coefficient
            initial_interval
            maximum_attempts
            maximum_interval
            non_retryable_error_types
          }
        }
        set_state
        set_vars
        disabled
        _prev_edges
        layout {
          x
          y
        }
      }
      retry_policy {
        backoff_coefficient
        initial_interval
        maximum_attempts
        maximum_interval
        non_retryable_error_types
      }
      triggers {
        params
        type
        layout {
          x
          y
        }
      }
      layout {
        viewport {
          x
          y
          zoom
        }
      }
      hooks {
        always {
          params
          type
        }
        failure {
          params
          type
        }
        success {
          params
          type
        }
      }
    }
    account_id
    created_at
    created_by
    id
    last_execution_status
    name
    status
    live_version_id
    live_version_number
    live_version_name
    live_version_status
    draft_version_id
    draft_version_number
    draft_version_name
    draft_differs_from_live
    tags
    tenant_id
    updated_at
    updated_by
    created_from_session_id
    ai_invocable
    ai_auto_approve
    description
    approval_skips {
      task_id
      gated_task_id
      answer
      undo
      clean_runs
      allowed_by
      allowed_by_name
      allowed_at
    }
  }
}
`;

export const LIST_WORKFLOWS = `
query ListWorkflows($accountIds:[String!], $status:String, $last_execution_status:String, $type:String, $limit:Int, $next_page_token:String, $name:String, $tags:String, $created_by:String) {
  workflow_list(request: {account_ids: $accountIds, status: $status, last_execution_status: $last_execution_status, type: $type, limit: $limit, next_page_token: $next_page_token, name: $name, tags: $tags, created_by: $created_by}) {
    next_page_token
    total_count
    workflows {
      account_id
      created_at
      created_by_user {
        display_name
        username
      }
      id
      created_from_session_id
      last_execution_status
      name
      status
      live_version_id
      live_version_number
      live_version_name
      tags
      updated_at
      updated_by_user {
        display_name
        username
      }
      last_execution_time
      last_execution_version
      last_execution_failed_step_count
      definition {
        triggers {
          type
        }
        inputs {
          default
          description
          id
          type
        }
      }
    }
  }
}
`;

export const LIST_TASK_DEFINITIONS = `
query ListTaskDefinitions {
  workflow_list_taskdefinitions(params: {}) {
    tasks {
      description
      input_schema
      name
      output_schema
      aliases
    }
  }
}
`;
export const LIST_MCP_TOOLS = `
mutation ListMCPTools($accountId: String!, $params: jsonb!) {
  workflow_list_mcp_tools(account_id: $accountId, params: $params) {
    tools {
      name
      description
    }
  }
}
`;

export const CREATE_WORKFLOW = `
mutation CreateWorkflow($request: WorkflowCreateRequest!) {
  workflow_create(request: $request) {
    id
  }
}
`;

export const VALIDATE_WORKFLOW = `
mutation ValidateWorkflow($request: WorkflowValidateRequest!) {
  workflow_validate(request: $request) {
    message
  }
}
`;

export const UPDATE_WORKFLOW = `
mutation UpdateWorkflow($request: WorkflowUpdateRequest!) {
  workflow_update(request: $request) {
    account_id
    created_at
    created_by
    definition
    id
    status
    name
    tags
    updated_at
    updated_by
  }
}
`;

export const LIST_WORKFLOW_VERSIONS = `
query ListWorkflowVersions($accountId: String!, $workflowId: String!) {
  workflow_list_versions(request: {account_id: $accountId, id: $workflowId}) {
    versions {
      id
      workflow_id
      version_number
      source
      restored_from_version
      name
      description
      is_live
      status
      created_by
      created_by_user {
        id
        display_name
      }
      created_at
    }
  }
}
`;

export const UPDATE_WORKFLOW_VERSION_STATUS = `
mutation UpdateWorkflowVersionStatus($accountId: String!, $workflowId: String!, $versionNumber: Int!, $status: String!) {
  workflows_update_version_status(request: {account_id: $accountId, id: $workflowId, version_number: $versionNumber, status: $status}) {
    id
    workflow_id
    version_number
    is_live
    status
  }
}
`;

export const GET_WORKFLOW_VERSION = `
query GetWorkflowVersion($accountId: String!, $workflowId: String!, $versionNumber: Int!) {
  workflow_get_version(request: {account_id: $accountId, id: $workflowId, version_number: $versionNumber}) {
    id
    workflow_id
    version_number
    definition
    source
    restored_from_version
    name
    description
    is_live
    created_by
    created_by_user {
      id
      display_name
    }
    created_at
  }
}
`;

export const RESTORE_WORKFLOW_VERSION = `
mutation RestoreWorkflowVersion($accountId: String!, $workflowId: String!, $versionNumber: Int!) {
  workflows_update_definition(request: {account_id: $accountId, id: $workflowId, version_number: $versionNumber}) {
    account_id
    created_at
    created_by
    definition
    id
    status
    name
    tags
    updated_at
    updated_by
    live_version_id
    live_version_number
    live_version_name
    live_version_status
    draft_version_id
    draft_version_number
    draft_version_name
  }
}
`;

export const PUBLISH_WORKFLOW_VERSION = `
mutation PublishWorkflowVersion($accountId: String!, $workflowId: String!, $name: String, $description: String, $setLive: Boolean, $status: String) {
  workflows_create_version(request: {account_id: $accountId, id: $workflowId, name: $name, description: $description, set_live: $setLive, status: $status}) {
    id
    workflow_id
    version_number
    source
    name
    description
    is_live
    status
    created_by
    created_by_user {
      id
      display_name
    }
    created_at
  }
}
`;

export const MAKE_WORKFLOW_VERSION_LIVE = `
mutation MakeWorkflowVersionLive($accountId: String!, $workflowId: String!, $versionNumber: Int!) {
  workflows_update_live_version(request: {account_id: $accountId, id: $workflowId, version_number: $versionNumber}) {
    id
    name
    status
    definition
    live_version_id
    live_version_number
    live_version_name
    live_version_status
    draft_version_id
    draft_version_number
    draft_version_name
    updated_at
  }
}
`;

export const DELETE_WORKFLOW_VERSION = `
mutation DeleteWorkflowVersion($accountId: String!, $workflowId: String!, $versionNumber: Int!) {
  workflows_delete_version(request: {account_id: $accountId, id: $workflowId, version_number: $versionNumber}) {
    deleted
    version_number
  }
}
`;

const APPROVAL_SKIP_FIELDS = `
      task_id
      gated_task_id
      answer
      undo
      clean_runs
      allowed_by
      allowed_by_name
      allowed_at`;

export const CHECK_APPROVAL_SKIP = `
query CheckApprovalSkip($accountId: String!, $workflowId: String!, $taskId: String!) {
  workflows_check_approval_skip(request: {account_id: $accountId, id: $workflowId, task_id: $taskId}) {
    task_id
    gated_task_id
    answer
    clean_runs
    required_runs
    eligible
    reasons
    skip {${APPROVAL_SKIP_FIELDS}
    }
    change {
      step_id
      kind
      namespace
      name
      direction
      change_by
      change_to
      limit
      pull_request
    }
  }
}
`;

export const UPDATE_APPROVAL_SKIP = `
mutation UpdateApprovalSkip($accountId: String!, $workflowId: String!, $taskId: String!, $enabled: Boolean!, $undo: String) {
  workflows_update_approval_skip(request: {account_id: $accountId, id: $workflowId, task_id: $taskId, enabled: $enabled, undo: $undo}) {${APPROVAL_SKIP_FIELDS}
  }
}
`;

export const UPDATE_WORKFLOW_VERSION_METADATA = `
mutation UpdateWorkflowVersionMetadata($accountId: String!, $workflowId: String!, $versionNumber: Int!, $name: String, $description: String) {
  workflows_update_version_metadata(request: {account_id: $accountId, id: $workflowId, version_number: $versionNumber, name: $name, description: $description}) {
    id
    workflow_id
    version_number
    name
    description
    is_live
  }
}
`;

export const LIST_WORKFLOW_EXECUTIONS = `
query listWorkflowExecutions($accountId:String!, $id:String!, $limit:Int, $next_page_token:String, $status:String, $trigger_type:String) {
  workflow_list_executions(request: {account_id: $accountId, id: $id, limit: $limit, next_page_token: $next_page_token, status: $status, trigger_type: $trigger_type}) {
    next_page_token
    executions {
      close_time
      id
      parent_workflow_id
      start_time
      status
      trigger_type
      triggered_by
      workflow_id
      version
      version_number
      failed_step_count
      first_failed_step
      first_failed_step_error
    }
  }
}
`;

export const LIST_WORKFLOW_EXECUTIONS_FOR_EVENT = `
query listWorkflowExecutionsForEvent($accountId: String!, $eventId: String!) {
  workflow_list_executions_for_event(request: {account_id: $accountId, event_id: $eventId}) {
    executions {
      workflow_id
      workflow_name
      id
      status
      start_time
      close_time
      triggered_by
      trigger_type
      version
      version_number
    }
  }
}
`;

export const GET_WORKFLOW_EXECUTION = `
query getWorkflowExecution($request: WorkflowExecutionGetRequest!) {
  workflow_get_execution(request: $request) {
    workflow_id
    id
    parent_workflow_id
    triggered_by
    status
    start_time
    close_time
    inputs
    workflow_result
    tasks {
      id
      type
      status
      start_time
      end_time
      input
      rendered_params
      output
      error
      attempt
      children
    }
    error
    definition
    definition_source
    version_id
    version_number
    version_name
    failed_step_count
    first_failed_step
    first_failed_step_error
  }
}
`;

export const TRIGGER_WORKFLOW = `
mutation triggerWorkflow($request: WorkflowTriggerRequest!) {
  workflow_execute(request: $request) {
    id
    execution_id
  }
}
`;

export const TRIGGER_TASK = `
mutation triggerTask($account_id: String!, $task_type: String!, $params: jsonb) {
  workflow_execute_task(account_id: $account_id, task_type: $task_type, params: $params)
}
`;

export const TRIGGER_WORKFLOW_DRYRUN = `
mutation triggerWorkflowDryrun($request: WorkflowDryrunRequest!) {
  workflow_dryrun_execute(request: $request) {
    status
    output
    error
    dryrun_id
    execution_id
    tasks {
      attempt
      children
      end_time
      error
      id
      output
      start_time
      status
      type
    }
  }
}
`;

export const CHECK_TRIGGER_MATCH = `
query checkTriggerMatch($request: WorkflowCheckTriggerMatchRequest!) {
  workflow_check_trigger_match(request: $request) {
    matched
    gate
    reason
    error
    filter
  }
}
`;

export const DELETE_WORKFLOW = `
mutation deleteWorkflow($accountId:String!, $id: String!) {
  workflow_delete(request: {account_id: $accountId, id: $id}){
  message
  }
}
`;

export const LIST_WORKFLOW_CALLERS = `
query listWorkflowCallers($accountId:String!, $id: String!) {
  workflow_list_callers(request: {account_id: $accountId, id: $id}) {
    callers {
      id
      name
      status
    }
  }
}
`;

export const RETRIGGER_WORKFLOW_EXECUTION = `
mutation retriggerWorkflowExecution($request: WorkflowRetriggerRequest!) {
  workflow_replay_execution(request: $request) {
    id
    execution_id
  }
}
`;

export const CANCEL_WORKFLOW_EXECUTION = `
mutation cancelWorkflowExecution($request: WorkflowCancelRequest!) {
  workflow_cancel_execution(request: $request) {
    message
  }
}
`;

export const COMPLETE_APPROVAL = `
mutation completeWorkflowApproval($request: WorkflowCompleteApprovalRequest!) {
  workflow_complete_approval(request: $request) {
    message
  }
}
`;

export const PAUSE_WORKFLOW = `
mutation pauseWorkflow($accountId:String!, $id: String!) {
  workflow_pause(request: {account_id: $accountId, id: $id}) {
    data
  }
}
`;

export const RESUME_WORKFLOW = `
mutation resumeWorkflow($accountId:String!, $id: String!) {
  workflow_resume(request: {account_id: $accountId, id: $id}) {
    data
  }
}
`;

export const CONFIG_LIST = `
mutation configList($request: ConfigListRequest!) {
  config_list(request: $request) {
    id
    key
    value
    type
    labels
    metadata
    tenant_id
    account_id
    created_at
    updated_at
    created_by
    updated_by
  }
}
`;

export const CONFIG_SAVE = `
mutation configSave($request: ConfigSaveInput!) {
  config_save(request: $request) {
    id
  }
}`;

export const CONFIG_DELETE = `
mutation configDelete($request: ConfigDeleteInput!) {
  config_delete(request: $request) {
    message
  }
}`;

export const AI_GENERATE_WORKFLOW = `
query AiGenerateWorkflow($request: AIGenerateWorkflowRequest!) {
  ai_generate_workflow(request: $request) {
    data {
      response
      query
      chain_name
      conversation_id
      session_id
      message_id
      agent_id
      status
      followup {
        data {
          response
          chain_name
          conversation_id
          message_id
        }
      }
    }
  }
}
`;

export const workflows_count = `
query WorkflowCount($request: WorkflowCountRequest!) {
  workflows_count(request: $request) {
    count
  }
}
`;

export const workflows_count_executions = `
query WorkflowExecutionCount($request: WorkflowExecutionCountRequest!) {
  workflows_count_executions(request: $request) {
    count
  }
}
`;

// Cross-automation execution dashboard. Note there is no sort argument: the
// Temporal visibility store backing these actions cannot ORDER BY, so results
// are always newest-first.
export const LIST_ACCOUNT_EXECUTIONS = `
query ListAccountExecutions($request: AccountExecutionListRequest!) {
  executions_list(request: $request) {
    next_page_token
    total_count
    total_is_approximate
    executions {
      id
      account_id
      workflow_id
      workflow_name
      status
      start_time
      close_time
      duration_ms
      trigger_type
      triggered_by
      user_name
      failure_reason
      version_number
      failed_step_count
      first_failed_step
      first_failed_step_error
    }
  }
}
`;

export const AGGREGATE_EXECUTIONS = `
query AggregateExecutions($request: ExecutionAggregateRequest!) {
  executions_aggregate(request: $request) {
    total
    succeeded
    failed
    running
    timed_out
    terminated
    canceled
    counts_are_approximate
    top_failed_is_approximate
    retention_days
    top_failed {
      workflow_id
      workflow_name
      failure_count
    }
  }
}
`;

export const LIST_WORKFLOW_TEMPLATES = `
query ListWorkflowTemplates($request: WorkflowListTemplateRequest!) {
  workflow_list_template(request: $request) {
    total_count
    next_page_token
    templates {
      id
      name
      description
      category
      icon
      definition {
        version
        inputs {
          id
          description
          type
          default
          required
        }
        triggers {
          type
          params
        }
        tasks {
          id
          type
          params
          depends_on
          if
          timeout
          hooks {
            success { type params }
            failure { type params }
            always { type params }
          }
          failure_policy {
            action
            retry {
              backoff_coefficient
              initial_interval
              maximum_attempts
              maximum_interval
            }
          }
          set_state
          set_vars
          disabled
          _prev_edges
        }
        hooks {
          success { type params }
          failure { type params }
          always { type params }
        }
        retry_policy {
          backoff_coefficient
          initial_interval
          maximum_attempts
          maximum_interval
        }
        timeout
      }
      template_variables {
        id
        input_ref
        display_name
        help_text
        placeholder
        validation
        required
        group
        type
        options
      }
      tags
      is_system
      status
      created_at
      updated_at
    }
  }
}
`;

const GET_WORKFLOW_ACCOUNT = `
query GetWorkflowAccount($workflowId:String!) {
  workflow_get_account(request: {id: $workflowId}) {
    id
    account_id
  }
}
`;

const apiWorkflow = {
  /** Resolves the account of a workflow, for a link that has no ?accountId=. */
  async getWorkflowAccount(workflowId: string) {
    try {
      const response = await queryGraphQL(GET_WORKFLOW_ACCOUNT, 'GetWorkflowAccount', { workflowId });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
        status: response?.status,
      };
    } catch (error) {
      return { data: null, errors: [error], status: undefined };
    }
  },
  async getWorkflowById(accountId: string, workflowId: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = GET_WORKFLOW_BY_ID;
      const variables = { accountId, workflowId };

      const response = await queryGraphQL(query, 'GetWorkflowById', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  /**
   * Lists automations across `accountIds`. The Automations page is tenant-level
   * with an account filter, so an empty/omitted `accountIds` means "every
   * account the caller can read" rather than "none".
   */
  async listWorkflows(
    accountIds?: string[],
    status?: string,
    lastExecutionStatus?: string,
    type?: string,
    limit?: number,
    nextPageToken?: string,
    name?: string,
    tags?: string,
    createdBy?: string
  ) {
    if (accountIds?.length === 1 && accountIds[0] === 'demo') return { data: null, errors: null };
    try {
      const query = LIST_WORKFLOWS;
      const variables: any = { status, last_execution_status: lastExecutionStatus, type };

      // Omit the filter entirely when nothing is selected — sending an empty
      // array would read as "no accounts" rather than "no filter".
      if (accountIds?.length) {
        variables.accountIds = accountIds;
      }

      // Only add limit if provided
      if (limit) {
        variables.limit = limit;
      }

      // Only add next_page_token if provided and valid (non-empty string)
      if (nextPageToken && nextPageToken.trim() !== '') {
        variables.next_page_token = nextPageToken;
      }

      // Name and tags arrive as typed (search box, URL, saved filters). Trim them:
      // a pasted space would be part of the substring match and find nothing.
      const trimmedName = name?.trim();
      if (trimmedName) {
        variables.name = trimmedName;
      }

      const trimmedTags = tags?.trim();
      if (trimmedTags) {
        variables.tags = trimmedTags;
      }

      // Only add created_by if provided and valid (non-empty string)
      if (createdBy && createdBy.trim() !== '') {
        variables.created_by = createdBy;
      }

      const response = await queryGraphQL(query, 'ListWorkflows', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async listTaskDefinitions() {
    try {
      const query = LIST_TASK_DEFINITIONS;

      // A stalled branding fetch must not hold back the task list; fall back to the default title.
      let brandingTimer: ReturnType<typeof setTimeout> | undefined;
      const brandingReady = Promise.race([
        whenBrandingReady(),
        new Promise((resolve) => {
          brandingTimer = setTimeout(resolve, 3000);
        }),
      ]);
      const [response] = await Promise.all([queryGraphQL(query, 'ListTaskDefinitions', {}), brandingReady]).finally(() =>
        clearTimeout(brandingTimer)
      );
      // runbook-server has no tenant branding. Task descriptions get copied into
      // workflow node state, so brand them here once, after branding resolves.
      const brandTitle = getBrandTitle();
      response?.data?.data?.workflow_list_taskdefinitions?.tasks?.forEach((task: { description?: string }) => {
        // Replacer function: a brand containing `$` must not be read as a replacement pattern
        if (task.description) task.description = task.description.replace(/\bNudgebee\b/g, () => brandTitle);
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async createWorkflow(request: WorkflowCreateRequest) {
    try {
      const query = CREATE_WORKFLOW;
      const variables = { request };

      const response = await queryGraphQL(query, 'CreateWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async updateWorkflow(request: WorkflowUpdateRequest) {
    try {
      const query = UPDATE_WORKFLOW;
      const variables = { request };

      const response = await queryGraphQL(query, 'UpdateWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async validateWorkflow(request: WorkflowValidateRequest) {
    try {
      const query = VALIDATE_WORKFLOW;
      const variables = { request };

      const response = await queryGraphQL(query, 'ValidateWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async ListWorkflowExecutions(accountId: string, workflowId: string, limit?: number, nextPageToken?: string, status?: string, triggerType?: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = LIST_WORKFLOW_EXECUTIONS;
      const variables: any = {
        accountId,
        id: workflowId,
      };

      // Only add limit if provided
      if (limit) {
        variables.limit = limit;
      }

      // Only add next_page_token if provided and valid (non-empty string)
      if (nextPageToken && nextPageToken.trim() !== '') {
        variables.next_page_token = nextPageToken;
      }

      // Only add status if provided and valid (non-empty string)
      if (status && status.trim() !== '') {
        variables.status = status;
      }

      // Only add trigger_type if provided and valid (non-empty string)
      if (triggerType && triggerType.trim() !== '') {
        variables.trigger_type = triggerType;
      }

      const response = await queryGraphQL(query, 'listWorkflowExecutions', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async listExecutionsForEvent(accountId: string, eventId: string) {
    if (accountId === 'demo' || !accountId || !eventId) return { data: { executions: [] }, errors: null };
    try {
      const response = await queryGraphQL(LIST_WORKFLOW_EXECUTIONS_FOR_EVENT, 'listWorkflowExecutionsForEvent', { accountId, eventId });
      const executions = response?.data?.data?.workflow_list_executions_for_event?.executions || [];
      return { data: { executions }, errors: response?.data?.errors };
    } catch (error) {
      return { data: { executions: [] }, errors: [error] };
    }
  },
  async getWorkflowExecution(accountId: string, workflowId: string, executionId: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = GET_WORKFLOW_EXECUTION;
      const request = {
        account_id: accountId,
        id: executionId,
        workflow_id: workflowId,
      };

      const response = await queryGraphQL(query, 'getWorkflowExecution', { request });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return error;
    }
  },
  async triggerWorkflow(request: WorkflowTriggerRequest) {
    try {
      const query = TRIGGER_WORKFLOW;
      const variables = { request };

      const response = await queryGraphQL(query, 'triggerWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to trigger workflow:', error);
      return error;
    }
  },
  async triggerTask(accountId: string, taskType: string, params: any) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = TRIGGER_TASK;
      const variables = {
        account_id: accountId,
        task_type: taskType,
        params,
      };

      const response = await queryGraphQL(query, 'triggerTask', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to trigger task:', error);
      return error;
    }
  },
  async triggerWorkflowDryRun(request: WorkflowDryRunRequest) {
    try {
      const query = TRIGGER_WORKFLOW_DRYRUN;
      const variables = { request };

      const response = await queryGraphQL(query, 'triggerWorkflowDryrun', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to dry-run workflow:', error);
      return error;
    }
  },
  async checkTriggerMatch(request: CheckTriggerMatchRequest) {
    try {
      const query = CHECK_TRIGGER_MATCH;
      const variables = { request };

      const response = await queryGraphQL(query, 'checkTriggerMatch', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to check trigger match:', error);
      return error;
    }
  },
  async deleteWorkflow(accountId: string, id: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = DELETE_WORKFLOW;
      const variables = { accountId, id };

      const response = await queryGraphQL(query, 'deleteWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to delete workflow:', error);
    }
  },
  // listCallers returns workflows whose definition references the given workflow
  // via core.call-workflow. Used by the delete-confirmation modal to warn the
  // user that other automations will break if this workflow is removed.
  async listCallers(accountId: string, id: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const response = await queryGraphQL(LIST_WORKFLOW_CALLERS, 'listWorkflowCallers', { accountId, id });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to list workflow callers:', error);
      return { data: null, errors: [{ message: 'Failed to load workflow callers' }] };
    }
  },
  async pauseWorkflow(accountId: string, id: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = PAUSE_WORKFLOW;
      const variables = { accountId, id };

      const response = await queryGraphQL(query, 'pauseWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to pause workflow:', error);
    }
  },
  async resumeWorkflow(accountId: string, id: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = RESUME_WORKFLOW;
      const variables = { accountId, id };

      const response = await queryGraphQL(query, 'resumeWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to resume workflow:', error);
      return {
        data: null,
        errors: [error],
      };
    }
  },
  async retriggerExecution(request: WorkflowRetriggerRequest) {
    try {
      const query = RETRIGGER_WORKFLOW_EXECUTION;
      const variables = { request };

      const response = await queryGraphQL(query, 'retriggerWorkflowExecution', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to retrigger workflow execution:', error);
      return {
        data: null,
        errors: [error],
      };
    }
  },
  async cancelExecution(request: WorkflowCancelRequest) {
    try {
      const query = CANCEL_WORKFLOW_EXECUTION;
      const variables = { request };

      const response = await queryGraphQL(query, 'cancelWorkflowExecution', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to cancel workflow execution:', error);
      return {
        data: null,
        errors: [error],
      };
    }
  },
  async completeApproval(request: WorkflowCompleteApprovalRequest) {
    try {
      const query = COMPLETE_APPROVAL;
      const variables = { request };

      const response = await queryGraphQL(query, 'completeWorkflowApproval', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to complete workflow approval:', error);
      return {
        data: null,
        errors: [error],
      };
    }
  },
  // accountId is optional. Pass an empty string (or undefined) to operate on
  // tenant-level configs (shared across all accounts in the tenant). Pass a
  // real account id to operate on the merged tenant+account effective view
  // (account rows override tenant rows on key collision).
  async listConfigs(accountId: string, labels?: any, decrypt?: boolean) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = CONFIG_LIST;
      const variables: any = {
        request: {
          labels,
          decrypt,
        },
      };
      if (accountId) {
        variables.request.account_id = accountId;
      }

      const response = await queryGraphQL(query, 'configList', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to list configs:', error);
      return error;
    }
  },
  async saveConfig(accountId: string, config: any) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = CONFIG_SAVE;
      const variables: any = {
        request: {
          config,
        },
      };
      if (accountId) {
        variables.request.account_id = accountId;
      }

      const response = await queryGraphQL(query, 'configSave', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to save config:', error);
      return error;
    }
  },
  async deleteConfig(accountId: string, key: string) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = CONFIG_DELETE;
      const variables: any = {
        request: {
          key,
        },
      };
      if (accountId) {
        variables.request.account_id = accountId;
      }

      const response = await queryGraphQL(query, 'configDelete', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to delete config:', error);
      return error;
    }
  },
  async aiGenerateWorkflow(
    accountId: string,
    query: string,
    conversationId?: string,
    sessionId?: string,
    config?: { llm_provider?: string; llm_model_name?: string; workflow_id?: string },
    async?: boolean,
    messageId?: string,
    agentId?: string,
    source?: string
  ) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const gqlQuery = AI_GENERATE_WORKFLOW;
      const variables: any = {
        request: {
          account_id: accountId,
          query: query,
          conversation_id: conversationId,
          session_id: sessionId,
          async: async ?? false,
          message_id: messageId,
          agent_id: agentId,
        },
      };

      // Conversation source — when set to a non-"WorkflowBuilder" source (e.g.
      // "Automation"), the llm-server auto-saves the generated workflow server-side
      // and returns a summary instead of raw JSON. The standalone "Create Automation"
      // flow uses this so the workflow is persisted (shows in the Automations list)
      // rather than handed back as an ephemeral draft.
      if (source) {
        variables.request.source = source;
      }

      // Add config if provided
      if (config) {
        variables.request.config = config;
      }

      const response = await queryGraphQL(gqlQuery, 'AiGenerateWorkflow', variables);
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to generate workflow with AI:', error);
      return { data: null, errors: [error] };
    }
  },
  async getWorkflowCount(accountId: string, filters?: { status?: string; triggerType?: string }) {
    if (accountId === 'demo') return { data: null, errors: null };
    try {
      const query = workflows_count;
      const request: any = {
        account_id: accountId,
      };

      if (filters?.status) {
        request.status = filters.status;
      }

      if (filters?.triggerType) {
        request.trigger_type = filters.triggerType;
      }

      const response = await queryGraphQL(query, 'WorkflowCount', { request });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to get workflow count:', error);
      return { data: null, errors: [error] };
    }
  },
  async getWorkflowExecutionCount(
    accountId: string,
    filters?: {
      startDate?: Date;
      endDate?: Date;
      status?: string;
      triggerType?: string;
      workflowId?: string;
    }
  ) {
    try {
      if (accountId === 'demo') return { data: null, errors: null };
      const query = workflows_count_executions;
      const request: any = {
        account_id: accountId,
      };

      if (filters?.startDate) {
        request.start_date = filters.startDate.toISOString();
      }

      if (filters?.endDate) {
        request.end_date = filters.endDate.toISOString();
      }

      if (filters?.status) {
        request.status = filters.status;
      }

      if (filters?.triggerType) {
        request.trigger_type = filters.triggerType;
      }

      if (filters?.workflowId) {
        request.workflow_id = filters.workflowId;
      }

      const response = await queryGraphQL(query, 'WorkflowExecutionCount', { request });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to get workflow execution count:', error);
      return { data: null, errors: [error] };
    }
  },
  /**
   * Lists executions across `accountIds`. Empty/omitted means every account the
   * caller can read — the Executions tab is tenant-level.
   */
  async listAccountExecutions(accountIds: string[] | undefined, request: AccountExecutionListRequest) {
    try {
      if (accountIds?.length === 1 && accountIds[0] === 'demo') return { data: null, errors: null };
      const response = await queryGraphQL(LIST_ACCOUNT_EXECUTIONS, 'ListAccountExecutions', {
        request: { ...request, ...(accountIds?.length ? { account_ids: accountIds } : {}) },
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to list account executions:', error);
      return { data: null, errors: [error] };
    }
  },
  async aggregateExecutions(accountIds: string[] | undefined, request: ExecutionAggregateRequest) {
    try {
      if (accountIds?.length === 1 && accountIds[0] === 'demo') return { data: null, errors: null };
      const response = await queryGraphQL(AGGREGATE_EXECUTIONS, 'AggregateExecutions', {
        request: { ...request, ...(accountIds?.length ? { account_ids: accountIds } : {}) },
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to aggregate executions:', error);
      return { data: null, errors: [error] };
    }
  },
  async listTemplates(
    category?: string,
    name?: string,
    limit?: number,
    nextPageToken?: string,
    eventSources?: string[],
    alertNames?: string[],
    subjectTypes?: string[],
    labels?: string[]
  ) {
    try {
      const request: any = { type: 'system' };
      if (category) request.category = category;
      if (name) request.name = name;
      if (limit) request.limit = limit;
      if (nextPageToken) request.next_page_token = nextPageToken;
      if (eventSources?.length) request.event_sources = eventSources;
      if (alertNames?.length) request.alert_names = alertNames;
      if (subjectTypes?.length) request.subject_types = subjectTypes;
      if (labels?.length) request.labels = labels;

      const response = await queryGraphQL(LIST_WORKFLOW_TEMPLATES, 'ListWorkflowTemplates', { request });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to list workflow templates:', error);
      return { data: null, errors: [error] };
    }
  },
  async listMCPTools(accountId: string, params: Record<string, any>) {
    try {
      if (accountId === 'demo') return { data: null, errors: null };
      const response = await queryGraphQL(LIST_MCP_TOOLS, 'ListMCPTools', { accountId, params });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      return { data: null, errors: [error] };
    }
  },
  async listWorkflowVersions(accountId: string, workflowId: string) {
    try {
      const response = await queryGraphQL(LIST_WORKFLOW_VERSIONS, 'ListWorkflowVersions', {
        accountId,
        workflowId,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to list workflow versions:', error);
      return { data: null, errors: [error] };
    }
  },
  async updateWorkflowVersionStatus(accountId: string, workflowId: string, versionNumber: number, status: 'ACTIVE' | 'PAUSED' | 'INACTIVE') {
    try {
      const response = await queryGraphQL(UPDATE_WORKFLOW_VERSION_STATUS, 'UpdateWorkflowVersionStatus', {
        accountId,
        workflowId,
        versionNumber,
        status,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to update workflow version status:', error);
      return { data: null, errors: [error] };
    }
  },
  async getWorkflowVersion(accountId: string, workflowId: string, versionNumber: number) {
    try {
      const response = await queryGraphQL(GET_WORKFLOW_VERSION, 'GetWorkflowVersion', {
        accountId,
        workflowId,
        versionNumber,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to get workflow version:', error);
      return { data: null, errors: [error] };
    }
  },
  async restoreWorkflowVersion(accountId: string, workflowId: string, versionNumber: number) {
    try {
      const response = await queryGraphQL(RESTORE_WORKFLOW_VERSION, 'RestoreWorkflowVersion', {
        accountId,
        workflowId,
        versionNumber,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to restore workflow version:', error);
      return { data: null, errors: [error] };
    }
  },
  async publishWorkflowVersion(
    accountId: string,
    workflowId: string,
    options?: { name?: string | null; description?: string | null; setLive?: boolean; status?: 'ACTIVE' | 'PAUSED' | 'INACTIVE' | null }
  ) {
    try {
      const response = await queryGraphQL(PUBLISH_WORKFLOW_VERSION, 'PublishWorkflowVersion', {
        accountId,
        workflowId,
        name: options?.name ?? null,
        description: options?.description ?? null,
        setLive: options?.setLive ?? true,
        // Backend defaults to PAUSED when status is empty/missing; we pass null
        // when caller didn't specify so the backend default applies.
        status: options?.status ?? null,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to publish workflow version:', error);
      return { data: null, errors: [error] };
    }
  },
  async makeWorkflowVersionLive(accountId: string, workflowId: string, versionNumber: number) {
    try {
      const response = await queryGraphQL(MAKE_WORKFLOW_VERSION_LIVE, 'MakeWorkflowVersionLive', {
        accountId,
        workflowId,
        versionNumber,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to make workflow version live:', error);
      return { data: null, errors: [error] };
    }
  },
  async deleteWorkflowVersion(accountId: string, workflowId: string, versionNumber: number) {
    try {
      const response = await queryGraphQL(DELETE_WORKFLOW_VERSION, 'DeleteWorkflowVersion', {
        accountId,
        workflowId,
        versionNumber,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to delete workflow version:', error);
      return { data: null, errors: [error] };
    }
  },
  async updateWorkflowVersionMetadata(
    accountId: string,
    workflowId: string,
    versionNumber: number,
    updates: { name?: string | null; description?: string | null }
  ) {
    try {
      const response = await queryGraphQL(UPDATE_WORKFLOW_VERSION_METADATA, 'UpdateWorkflowVersionMetadata', {
        accountId,
        workflowId,
        versionNumber,
        name: updates.name ?? null,
        description: updates.description ?? null,
      });
      return {
        data: response?.data?.data,
        errors: response?.data?.errors,
      };
    } catch (error) {
      console.error('Failed to update workflow version metadata:', error);
      return { data: null, errors: [error] };
    }
  },
  /** Whether an approval step may run without asking, counting its clean runs. Account admins only. */
  async checkApprovalSkip(accountId: string, workflowId: string, taskId: string): Promise<{ data: ApprovalSkipCheck | null; errors?: any[] }> {
    try {
      const response = await queryGraphQL(CHECK_APPROVAL_SKIP, 'CheckApprovalSkip', { accountId, workflowId, taskId });
      return { data: response?.data?.data?.workflows_check_approval_skip ?? null, errors: response?.data?.errors };
    } catch (error) {
      console.error('Failed to check approval skip:', error);
      return { data: null, errors: [error] };
    }
  },
  /** Mark an approval step to run without asking (enabled, with an undo note), or remove the mark. */
  async updateApprovalSkip(
    accountId: string,
    workflowId: string,
    taskId: string,
    enabled: boolean,
    undo = ''
  ): Promise<{ data: ApprovalSkip | null; errors?: any[] }> {
    try {
      const response = await queryGraphQL(UPDATE_APPROVAL_SKIP, 'UpdateApprovalSkip', { accountId, workflowId, taskId, enabled, undo });
      return { data: response?.data?.data?.workflows_update_approval_skip ?? null, errors: response?.data?.errors };
    } catch (error) {
      console.error('Failed to update approval skip:', error);
      return { data: null, errors: [error] };
    }
  },
};

export default apiWorkflow;
