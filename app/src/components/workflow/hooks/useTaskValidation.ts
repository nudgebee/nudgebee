import { useMemo } from 'react';
import { isCronExpressionValid, validateCron } from 'src/utils/cron';
import { validateDateTemplate } from 'src/utils/templateValidation';
import { isTemplateString, isValidUrl, isUrlFieldName } from 'src/utils/url';
import { SUBTASK_BLOCKED_TYPES } from '../constants/subtaskConstants';

// Validate a container node's nested sub-task list ({id, type, params} entries)
// shared by core.foreach and core.group. Error keys use the `tasks[i].<field>`
// prefix the SubTasksEditor slices per accordion; nested param errors recurse
// through validateTaskData. `containerLabel` shapes the blocked-type message
// (e.g. "foreach loop" / "group").
const validateSubTasks = (
  subTasks: any[],
  blockedTypes: Set<string>,
  containerLabel: string,
  validationRules: any
): { errors: Record<string, string>; isValid: boolean } => {
  const errors: Record<string, string> = {};
  let isValid = true;

  if (subTasks.length === 0) {
    errors['tasks'] = 'At least one sub-task is required';
    isValid = false;
  }

  const seenIds = new Set<string>();
  subTasks.forEach((sub: any, i: number) => {
    const id = typeof sub?.id === 'string' ? sub.id.trim() : '';
    if (!id) {
      errors[`tasks[${i}].id`] = 'Sub-task name is required';
      isValid = false;
    } else if (seenIds.has(id)) {
      errors[`tasks[${i}].id`] = `Duplicate sub-task name "${id}"`;
      isValid = false;
    } else {
      seenIds.add(id);
    }

    if (!sub?.type) {
      errors[`tasks[${i}].type`] = 'Sub-task action is required';
      isValid = false;
      return;
    }
    if (blockedTypes.has(sub.type)) {
      errors[`tasks[${i}].type`] = `"${sub.type}" cannot run inside a ${containerLabel}`;
      isValid = false;
      return;
    }

    const nested = validateTaskData(sub.type, sub.params ?? {}, validationRules);
    if (!nested.isValid) {
      for (const [key, message] of Object.entries(nested.errors)) {
        errors[`tasks[${i}].params.${key}`] = message as string;
      }
      isValid = false;
    }
  });

  return { errors, isValid };
};

export const TCP_PORT_ERROR = 'port must be a number between 1 and 65535, or a service name such as https';

// Validation function for trigger configurations - validates required fields only
export const validateTriggerData = (triggerType: string, params: any): { errors: Record<string, string>; isValid: boolean } => {
  const errors: Record<string, string> = {};
  let isValid = true;

  switch (triggerType) {
    case 'schedule': {
      // Cron expression is required for schedule triggers, and must parse —
      // the API registers the Temporal schedule after the workflow row is
      // written, so an unparseable expression used to save a broken workflow.
      const cronCheck = validateCron(params?.cron ?? '');
      if (!cronCheck.valid) {
        errors.cron = cronCheck.error || 'Invalid cron expression';
        isValid = false;
      }
      break;
    }

    case 'webhook':
      // Integration name is required for webhook triggers
      if (!params?.integration_name?.trim()) {
        errors.integration_name = 'Integration name is required';
        isValid = false;
      }
      break;

    case 'event':
      break;

    case 'manual':
      // Manual trigger has no required fields
      break;

    default:
      // Unknown trigger types are considered valid
      break;
  }

  return { errors, isValid };
};

// Helper function to get nested value from object using dot notation
const getNestedValue = (obj: any, path: string): any => {
  return path.split('.').reduce((current, key) => current?.[key], obj);
};

export const useTaskValidation = (actionType: string, data: any) => {
  const validationResult = useMemo(() => {
    const rules: any[] = [];
    const errors: Record<string, string> = {};
    let isValid = true;

    for (const rule of rules) {
      const value = getNestedValue(data, rule.field);

      if (rule.required && (!value || value === '')) {
        errors[rule.field] = `${rule.field.replace(/([A-Z])/g, ' $1').toLowerCase()} is required`;
        isValid = false;
        continue;
      }

      if (rule.validator) {
        const error = rule.validator(value, data);
        if (error) {
          errors[rule.field] = error;
          isValid = false;
        }
      }
    }

    return { errors, isValid };
  }, [actionType, data]);

  return validationResult;
};

export const validateTaskData = (actionType: string, data: any, validationRules: any) => {
  // Handle case where validationRules is undefined or not an array
  if (!validationRules || !Array.isArray(validationRules)) {
    return { errors: {}, warnings: {}, isValid: true };
  }

  const taskDefinition = validationRules.find((item: any) => item.name === actionType);
  if (!taskDefinition?.input_schema) {
    return { errors: {}, warnings: {}, isValid: true };
  }

  const inputSchema = taskDefinition.input_schema;

  const errors: Record<string, string> = {};
  const warnings: Record<string, string> = {};
  let isValid = true;

  // Validate each field in the input schema
  for (const [fieldName, fieldSchema] of Object.entries(inputSchema)) {
    const fieldConfig = fieldSchema as any;
    const value = getNestedValue(data, fieldName) ?? fieldConfig.default;

    // Check conditional required (required_when)
    let isFieldRequired = !!fieldConfig.required;
    if (!isFieldRequired && fieldConfig.required_when) {
      const { field, value: allowedValues } = fieldConfig.required_when;
      const depValue = getNestedValue(data, field) ?? inputSchema[field]?.default;
      if (depValue !== undefined && depValue !== null && Array.isArray(allowedValues) && allowedValues.includes(depValue)) {
        isFieldRequired = true;
      }
    }

    // Check required fields
    if (isFieldRequired && (value === undefined || value === null || value === '')) {
      errors[fieldName] = `${fieldName
        .replace(/_/g, ' ')
        .replace(/([A-Z])/g, ' $1')
        .toLowerCase()
        .trim()} is required`;
      isValid = false;
      continue;
    }

    // Skip further validation if field is empty and not required
    if (value === undefined || value === null || value === '') {
      continue;
    }

    // Type-specific validation
    if (fieldConfig.type) {
      switch (fieldConfig.type) {
        case 'number':
        case 'integer':
          if (isNaN(Number(value))) {
            errors[fieldName] = `${fieldName
              .replace(/_/g, ' ')
              .replace(/([A-Z])/g, ' $1')
              .toLowerCase()
              .trim()} must be a valid number`;
            isValid = false;
          } else if (fieldConfig.type === 'integer' && !Number.isInteger(Number(value))) {
            errors[fieldName] = `${fieldName
              .replace(/_/g, ' ')
              .replace(/([A-Z])/g, ' $1')
              .toLowerCase()
              .trim()} must be an integer`;
            isValid = false;
          }
          break;

        case 'boolean':
          if (typeof value !== 'boolean' && value !== 'true' && value !== 'false') {
            errors[fieldName] = `${fieldName
              .replace(/_/g, ' ')
              .replace(/([A-Z])/g, ' $1')
              .toLowerCase()
              .trim()} must be a boolean value`;
            isValid = false;
          }
          break;

        case 'object':
          if (typeof value === 'string') {
            // Template references (Jinja/Go) resolve to a map at runtime via ProcessValue,
            // so a bare template string is a valid object-field value despite not being JSON.
            const isTemplate = /\{\{|\{%/.test(value);
            if (!isTemplate) {
              try {
                JSON.parse(value);
              } catch {
                errors[fieldName] = `${fieldName
                  .replace(/_/g, ' ')
                  .replace(/([A-Z])/g, ' $1')
                  .toLowerCase()
                  .trim()} must be valid JSON`;
                isValid = false;
              }
            }
          } else if (typeof value !== 'object') {
            errors[fieldName] = `${fieldName
              .replace(/_/g, ' ')
              .replace(/([A-Z])/g, ' $1')
              .toLowerCase()
              .trim()} must be an object`;
            isValid = false;
          }
          break;

        // Schema type "any" is how the backend spells "a JSON document, or a
        // template that resolves to one". Every `any` field on an *input*
        // schema wants JSON when handed a string — data.filter's `list`
        // (filter_task.go json.Unmarshal into []any), core.foreach's `items`
        // (foreach_task.go GetLoopConfig, same), and llm.a2a's `params`
        // (JSON-RPC params). The `any` fields that legitimately hold a bare
        // string — dns `answer`, http `body`, run_script `data` — are all on
        // output schemas, which this validator never sees.
        //
        // JsonEditor stores the raw string whenever JSON.parse failed, so a
        // non-template string arriving here is malformed JSON the user has no
        // other way to see: without this case the mistake travels to the task
        // executor and comes back as a Go parser error after Run (#34764).
        case 'any':
          if (typeof value === 'string' && !/\{\{|\{%/.test(value)) {
            try {
              JSON.parse(value);
            } catch (parseError: any) {
              errors[fieldName] = `${fieldName
                .replace(/_/g, ' ')
                .replace(/([A-Z])/g, ' $1')
                .toLowerCase()
                .trim()} must be valid JSON — ${parseError?.message || 'could not be parsed'}`;
              isValid = false;
            }
          }
          break;

        case 'string':
          if (typeof value !== 'string') {
            errors[fieldName] = `${fieldName
              .replace(/_/g, ' ')
              .replace(/([A-Z])/g, ' $1')
              .toLowerCase()
              .trim()} must be a string`;
            isValid = false;
          }
          break;
      }
    }

    // Enum validation
    if (fieldConfig.enum && Array.isArray(fieldConfig.enum)) {
      if (!fieldConfig.enum.includes(value)) {
        errors[fieldName] = `${fieldName
          .replace(/_/g, ' ')
          .replace(/([A-Z])/g, ' $1')
          .toLowerCase()
          .trim()} must be one of: ${fieldConfig.enum.join(', ')}`;
        isValid = false;
      }
    }

    // Special validation for cron expressions
    if (fieldName.toLowerCase().includes('cron') || fieldName.toLowerCase().includes('schedule')) {
      if (typeof value === 'string' && value.trim() && !isCronExpressionValid(value)) {
        errors[fieldName] = `${fieldName
          .replace(/_/g, ' ')
          .replace(/([A-Z])/g, ' $1')
          .toLowerCase()
          .trim()} must be a valid cron expression`;
        isValid = false;
      }
    }

    // Email validation — covers single string fields (e.g. reply_to) and array
    // fields like `recipients` where users may type custom addresses via freeSolo.
    const fieldNameLower = fieldName.toLowerCase();
    const isEmailField = fieldNameLower.includes('email') || fieldNameLower === 'recipients' || fieldNameLower === 'recipient';
    if (isEmailField) {
      const emailRegex = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
      const valuesToCheck: string[] = Array.isArray(value)
        ? value.filter((v): v is string => typeof v === 'string' && v.trim().length > 0)
        : typeof value === 'string' && value.trim()
        ? [value]
        : [];

      const invalid = valuesToCheck.find((v) => !isTemplateString(v) && !emailRegex.test(v));
      if (invalid) {
        errors[fieldName] = `"${invalid}" is not a valid email address`;
        isValid = false;
      }
    }

    // URL validation
    if (isUrlFieldName(fieldName) && typeof value === 'string' && value.trim()) {
      if (!isTemplateString(value) && !isValidUrl(value)) {
        errors[fieldName] = `${fieldName
          .replace(/_/g, ' ')
          .replace(/([A-Z])/g, ' $1')
          .toLowerCase()
          .trim()} must be a valid URL`;
        isValid = false;
      }
    }

    // Date/time template validation — invalid tz() zones are hard errors; mixed
    // format dialects are advisory warnings. Recurse into nested maps/arrays so a
    // template inside e.g. `headers`, `env`, `set_vars`, or `set_state` is checked too —
    // the backend validator traverses these recursively.
    const extractStrings = (val: any): string[] => {
      if (typeof val === 'string') return [val];
      if (Array.isArray(val)) return val.flatMap(extractStrings);
      if (val && typeof val === 'object') return Object.values(val).flatMap(extractStrings);
      return [];
    };
    for (const str of extractStrings(value)) {
      const res = validateDateTemplate(str);
      if (res.error) {
        errors[fieldName] = res.error;
        isValid = false;
      }
      if (res.warnings.length > 0) {
        warnings[fieldName] = [warnings[fieldName], ...res.warnings].filter(Boolean).join(' ');
      }
    }
  }

  // Paired resize fields (change_by + change_to): exclusive, but one of them is
  // mandatory — a JSON-schema `required` flag can't express "exactly one of", so
  // tasks like k8s.pv_rightsize declared neither and the node validated as OK
  // with no resize value at all, failing only at execution ("either 'change_by'
  // or 'change_to' must be provided"). Gate mirrors the sidebar's synthetic
  // "Resize" dropdown: suppressed when the task exposes its own `scaling_mode`
  // selector (k8s.horizontal_rightsize), which drives visibility itself.
  const hasChangeGroup = !!inputSchema.change_by && !!inputSchema.change_to && !inputSchema.scaling_mode;
  if (hasChangeGroup) {
    const isBlank = (v: any) => v === undefined || v === null || (typeof v === 'string' && v.trim() === '');
    if (isBlank(data?.change_by) && isBlank(data?.change_to)) {
      errors.change_by = 'Resize value is required';
      errors.change_to = 'Resize value is required';
      isValid = false;
    }
  }

  // TCP port stays a string in the schema (saved steps hold "443"); match what the
  // task's LookupPort accepts: 1-65535, a service name like "https", or a template.
  if (actionType === 'network.tcp' && !errors.port) {
    const port = String(data?.port ?? '').trim();
    const isNumeric = /^\+?\d+$/.test(port) && Number(port) >= 1 && Number(port) <= 65535;
    const isServiceName = /^[a-z](?:[a-z0-9-]*[a-z0-9])?$/i.test(port);
    if (port && !isNumeric && !isServiceName && !isTemplateString(port)) {
      errors.port = TCP_PORT_ERROR;
      isValid = false;
    }
  }

  // Foreach / group: validate the nested sub-task list so the node warning icon
  // and save-gating fire without opening the tasks editor.
  if (actionType === 'core.foreach' || actionType === 'core.group') {
    const subTasks: any[] = Array.isArray(data?.tasks) ? data.tasks : [];
    const containerLabel = actionType === 'core.foreach' ? 'foreach loop' : 'group';
    const sub = validateSubTasks(subTasks, SUBTASK_BLOCKED_TYPES, containerLabel, validationRules);
    Object.assign(errors, sub.errors);
    if (!sub.isValid) isValid = false;
  }

  return { errors, warnings, isValid };
};
