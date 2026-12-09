import { Card } from '@ui/Card';
import { Stepper } from '@ui/Stepper';
import SafeIcon from '@shared/icons/SafeIcon';
import { checklistIcon } from '@assets';
import { Box, Typography } from '@mui/material';
import React, { useState, useRef, useEffect } from 'react';
import PropTypes from 'prop-types';
import apiAskNudgebee from '@api1/ask-nudgebee';
import { toast as snackbar } from '@ui/Toast';
import { Button } from '@ui/Button';
import Text from '@shared/format/Text';
import UploadFileIcon from '@mui/icons-material/UploadFile';
import CloseIcon from '@mui/icons-material/Close';
import { getLlmIdentifierValidationMessage, parseHttpResponseBodyMessage, getToolLabel } from 'src/utils/common';
import { ds } from '@utils/colors';
import { FormCard, FormField } from '@shared/forms/FormComponents';
import OrgScopeField, { isOrgItem, isOrgScope, SCOPE_SELECTED_ACCOUNTS } from './OrgScopeField';
import Callout from '@ui/Callout';
import { Checkbox } from '@ui/Checkbox';
import {
  ANSWER_FORMATS,
  NEW_AGENT_PROMPT_PLACEHOLDER,
  PROMPT_VARIABLES,
  answerFormatOf,
  promptToMarkdown,
  promptVariableNames,
  toolUsageNames,
  withAnswerFormat,
} from './agentPromptMarkdown';
import { AgentKnowledgeList, useAgentKnowledgePriorities } from './AgentKnowledgePriorities';

const MODEL_TIER_OPTIONS = [
  { label: 'Reasoning (default)', value: 'reasoning' },
  { label: 'Retrieval', value: 'retrieval' },
  { label: 'Summary', value: 'summary' },
];
const THINKING_LEVEL_OPTIONS = [
  { label: 'Minimal', value: 'minimal' },
  { label: 'Low (default)', value: 'low' },
  { label: 'Medium', value: 'medium' },
  { label: 'High', value: 'high' },
];
const CreateAgentNew = ({
  accountId,
  handleClose,
  allAgents,
  editMode,
  agentData,
  triggerSubmit,
  onSubmitStart,
  onSubmitEnd,
  customizeMode,
  scopeOptions = null,
  initialVisibility = 'account',
}) => {
  const [description, setDescription] = useState('');
  const [name, setName] = useState('');
  const [instructions, setInstructions] = useState('');
  // The stored prompt as the agent opened with it, and the text shown for it;
  // an edit that leaves the text alone saves the stored prompt unchanged.
  const [loadedPrompt, setLoadedPrompt] = useState({ stored: '', shown: '', converted: false });
  const [modelTier, setModelTier] = useState('reasoning');
  const [thinkingLevel, setThinkingLevel] = useState('low');
  // Step cap (config max_turns); '' leaves the server's limit.
  const [maxTurns, setMaxTurns] = useState('');
  const [memory, setMemory] = useState(false);
  const [readOnly, setReadOnly] = useState(false);
  // The server's limits max steps can lower: { max_turns, sub_agent_max_turns }.
  const [stepDefaults, setStepDefaults] = useState(null);
  const kbPriorities = useAgentKnowledgePriorities();
  const [status, setStatus] = useState(agentData?.status || '');

  const [toolOptions, setToolOptions] = useState([]);
  const [tools, setTools] = useState([]);
  const [loading, setLoading] = useState(false);
  const [errors, setErrors] = useState({
    name: '',
    description: '',
    tools: '',
    instructions: '',
    status: '',
  });
  const [ragData, setRagData] = useState([]);
  const [hasSubmitted, setHasSubmitted] = useState(false);
  // "Who can use it" — tenant admins creating a custom agent (#41073). Edits
  // change it from the list's "Who can use it" action instead.
  const showScope = !editMode && !customizeMode && Array.isArray(scopeOptions) && scopeOptions.length > 0;
  const [visibility, setVisibility] = useState(initialVisibility);
  const [scopeAccountIds, setScopeAccountIds] = useState([]);
  // An organisation agent can only use tools every account it reaches has:
  // offer the tenant-wide list without account-only custom tools (the backend
  // refuses those and names them).
  const orgAgent = (showScope && isOrgScope(visibility)) || (editMode && isOrgItem(agentData));
  const toolsAccountId = accountId;

  // Step navigation state
  const [activeStep, setActiveStep] = useState(1);

  // Refs for scrolling to each step
  const stepRefs = useRef([]);
  const fileInputRef = useRef(null);

  // Create individual refs for each step
  const statusRef = useRef(null); // For status card in edit mode
  const step1Ref = useRef(null);
  const step2Ref = useRef(null);
  const step3Ref = useRef(null);
  const step4Ref = useRef(null);
  const step5Ref = useRef(null);

  // Define agent creation steps
  // Files can be attached only when an agent is created.
  const showKnowledge = !editMode && !customizeMode;
  // Knowledge priorities are per account and keyed by agent name: set here for
  // an agent of this account. An organisation agent's are set from its row in
  // each account, and a system-agent override shares the system agent's name.
  const showSkills = !customizeMode && !orgAgent && !!accountId;
  const agentSteps = [
    ...(editMode ? [{ id: 'agent-status', title: 'Agent Status', description: 'Configure agent status and settings' }] : []),
    { id: 'agent-identity', title: 'Agent Identity', description: 'Define agent name and identity' },
    { id: 'behavior-guidelines', title: 'Instructions', description: 'Write how the agent works' },
    { id: 'tool-selection', title: 'Tool/Agent Selection', description: 'Select tools and agents' },
    ...(showSkills ? [{ id: 'skills', title: 'Skills', description: 'Knowledge to prioritize or always load' }] : []),
    ...(showKnowledge ? [{ id: 'knowledge-examples', title: 'Agent Files', description: 'Add files only this agent can reference' }] : []),
  ];
  const stepNumber = (id) => agentSteps.findIndex((step) => step.id === id) + 1;

  // Update stepRefs array when component mounts or updates
  useEffect(() => {
    stepRefs.current = [
      ...(editMode ? [statusRef.current] : []),
      step1Ref.current,
      step2Ref.current,
      step3Ref.current,
      ...(showSkills ? [step4Ref.current] : []),
      ...(showKnowledge ? [step5Ref.current] : []),
    ];
  }, [editMode, showSkills, showKnowledge]);

  // Common function to get active step styling
  const getActiveStepSx = (stepNumber) => {
    if (activeStep === stepNumber) {
      return {
        border: `1px solid var(--ds-blue-500)`,
        boxShadow: '0 4px 12px rgba(59, 130, 246, 0.15)',
      };
    }
    return {};
  };

  const scrollToStep = (stepNumber) => {
    setActiveStep(stepNumber);
    const stepIndex = stepNumber - 1;
    if (stepRefs.current[stepIndex]) {
      stepRefs.current[stepIndex].scrollIntoView({
        behavior: 'smooth',
        block: 'start',
        inline: 'nearest',
      });
    }
  };

  // Intersection Observer for scroll-based step detection
  useEffect(() => {
    let observer;
    // Wait for refs to be populated
    const timeoutId = setTimeout(() => {
      const validRefs = stepRefs.current.filter((ref) => ref !== null);
      if (validRefs.length === 0) {
        return;
      }

      observer = new IntersectionObserver(
        (entries) => {
          // Find the entry with the highest intersection ratio that's actually intersecting
          let mostVisibleEntry = null;
          let highestRatio = 0;

          entries.forEach((entry) => {
            if (entry.isIntersecting && entry.intersectionRatio > highestRatio) {
              mostVisibleEntry = entry;
              highestRatio = entry.intersectionRatio;
            }
          });

          if (mostVisibleEntry) {
            const stepIndex = stepRefs.current.findIndex((ref) => ref === mostVisibleEntry.target);
            if (stepIndex !== -1) {
              setActiveStep(stepIndex + 1);
            }
          }
        },
        {
          root: null,
          rootMargin: '-20% 0px -60% 0px', // Trigger when card is prominently in view
          threshold: [0.1, 0.3, 0.5, 0.7], // Multiple thresholds for better detection
        }
      );

      validRefs.forEach((ref) => {
        if (ref) {
          observer.observe(ref);
        }
      });
    }, 100); // Small delay to ensure refs are populated

    return () => {
      clearTimeout(timeoutId);
      if (observer) {
        observer.disconnect();
      }
    };
  }, [showSkills, showKnowledge]);

  // Step validation errors
  const getStepErrors = () => [
    ...(editMode ? [!!errors.status] : []), // Status step (edit mode only)
    !!(errors.name || errors.description), // Agent Identity
    !!(errors.instructions || errors.maxTurns), // Instructions
    !!errors.tools, // Tool/Agent Selection
    ...(showSkills ? [false] : []), // Skills
    ...(showKnowledge ? [false] : []), // Agent Files
  ];

  useEffect(() => {
    let active = true;
    apiAskNudgebee.getAgentDefaults(accountId).then((defaults) => {
      if (active && defaults) setStepDefaults(defaults);
    });
    return () => {
      active = false;
    };
  }, [accountId]);

  // Loaded once per account and agent: hiding the step (an organisation
  // visibility picked for a while) keeps what was ticked.
  const skillsLoadedFor = useRef(null);
  useEffect(() => {
    const key = `${accountId}|${editMode ? agentData?.name : ''}`;
    if (showSkills && skillsLoadedFor.current !== key) {
      skillsLoadedFor.current = key;
      // A new agent has no priorities of its own yet.
      kbPriorities.load(accountId, editMode ? agentData?.name : '');
    }
  }, [showSkills, accountId, editMode, agentData?.name]);

  useEffect(() => {
    let active = true;
    setToolOptions([]);
    apiAskNudgebee.listTools({ accountId: toolsAccountId }).then((res) => {
      if (!active) return;
      // An organisation agent may use built-in, MCP and organisation tools and
      // agents, not a custom one that belongs to one account.
      const listToolsResponse = (res?.data?.data?.ai_list_tools?.data ?? []).filter(
        (g) => !orgAgent || g.type !== 'custom' || g.executor_type === 'mcp' || (g.visibility && g.visibility !== 'account')
      );
      if (listToolsResponse.length > 0) {
        const GROUP_ORDER = { tool: 0, agent: 1, other: 2 };
        setToolOptions(
          listToolsResponse
            .map((g) => ({
              label: getToolLabel(g),
              value: g.name,
              group: g.nb_tool_type?.toLowerCase() || 'Other',
            }))
            .sort((a, b) => {
              const groupA = GROUP_ORDER[a.group] ?? 99;
              const groupB = GROUP_ORDER[b.group] ?? 99;

              if (groupA !== groupB) {
                return groupA - groupB;
              }
              return a.label.localeCompare(b.label); // sort within the group
            })
        );
      }
    });
    return () => {
      active = false;
    };
  }, [toolsAccountId, orgAgent]);

  useEffect(() => {
    if (editMode && agentData) {
      setName(agentData.name);
      setDescription(agentData.description);
      setTools(agentData.tools || []);
      setRagData(agentData.rags || []);

      const { markdown, converted } = promptToMarkdown(agentData.system_prompt);
      setInstructions(markdown);
      setLoadedPrompt({ stored: agentData.system_prompt || '', shown: markdown, converted });
      setModelTier(agentData.config?.model_tier || 'reasoning');
      setThinkingLevel(agentData.config?.thinking_level || 'low');
      setMaxTurns(agentData.config?.max_turns > 0 ? String(agentData.config.max_turns) : '');
      setMemory(agentData.config?.memory === true);
      setReadOnly(agentData.config?.read_only === true);
    }

    if (customizeMode && agentData) {
      // For customization, pre-fill the name and description but leave other fields empty for user customization
      setName(agentData.name);
      setDescription(agentData.description);
      setTools([]);
      setRagData([]);
      setInstructions('');
      setLoadedPrompt({ stored: '', shown: '', converted: false });
      setModelTier('reasoning');
      setThinkingLevel('low');
      setMaxTurns('');
      setMemory(false);
      setReadOnly(false);
    }
  }, [accountId, editMode, customizeMode, agentData]);

  const validateForm = () => {
    const newErrors = {
      name: nameValidation(name),
      description: descriptionValidation(description),
      instructions: instructionsValidation(instructions),
      maxTurns: maxTurnsValidation(maxTurns),
      status: editMode ? statusValidation(status) : '',
    };
    setErrors(newErrors);

    return !(newErrors.name || newErrors.description || newErrors.instructions || newErrors.maxTurns || (editMode && newErrors.status));
  };

  // The agent's stored config with the settings this form shows. A setting
  // left at its default is written only when the agent already had it.
  const agentConfig = () => {
    const config = { ...(editMode && agentData?.config ? agentData.config : {}) };
    if (modelTier !== 'reasoning' || 'model_tier' in config) {
      config.model_tier = modelTier;
    }
    if (thinkingLevel !== 'low' || 'thinking_level' in config) {
      config.thinking_level = thinkingLevel;
    }
    if (memory || 'memory' in config) {
      config.memory = memory;
    }
    if (readOnly || 'read_only' in config) {
      config.read_only = readOnly;
    }
    // Cleared: 0 means no cap (an empty config would leave the stored one as it is).
    if (maxTurns.trim()) {
      config.max_turns = Number(maxTurns);
    } else if ('max_turns' in config) {
      config.max_turns = 0;
    }
    return config;
  };

  // Knowledge priorities are written after the agent itself, under the name
  // they are keyed by; save reports its own result.
  const saveSkillsThenClose = async (agentName) => {
    if (showSkills) {
      await kbPriorities.save(accountId, agentName);
    }
    handleClose('success');
  };

  const descriptionValidation = (description) => {
    return !description.trim() ? 'Description cannot be empty.' : '';
  };

  const instructionsValidation = (instructions) => {
    if (!instructions.trim()) {
      return 'Instructions cannot be empty.';
    }
    // Tool usage for a tool the agent doesn't have. Names the agent already
    // had are left to the server, which also allows them.
    const selected = new Set(tools.map((t) => String(t?.value || t).toLowerCase()));
    const stored = new Set(toolUsageNames(loadedPrompt.shown).map((n) => n.toLowerCase()));
    const unknown = toolUsageNames(instructions).filter((n) => !selected.has(n.toLowerCase()) && !stored.has(n.toLowerCase()));
    if (unknown.length) {
      return `Tool Usage names ${unknown.join(', ')}, which ${unknown.length > 1 ? 'are not selected tools' : 'is not a selected tool'}.`;
    }
    // Only the listed variables get a value; the server refuses any other {{.name}} the agent did not already have.
    const known = new Set([
      ...PROMPT_VARIABLES.map((v) => v.name),
      ...(agentData?.system_prompt_variables || []),
      ...promptVariableNames(loadedPrompt.shown),
    ]);
    const unknownVariables = promptVariableNames(instructions).filter((n) => !known.has(n));
    return unknownVariables.length
      ? `{{.${unknownVariables[0]}}} has no value. The variables you can use are ${PROMPT_VARIABLES.map((v) => `{{.${v.name}}}`).join(', ')}.`
      : '';
  };

  const maxTurnsValidation = (value) => {
    if (!value.trim()) {
      return '';
    }
    if (!/^[1-9][0-9]*$/.test(value.trim())) {
      return 'Max steps must be a whole number above 0.';
    }
    if (stepDefaults?.max_turns && Number(value) > stepDefaults.max_turns) {
      return `Max steps can only lower the server limit of ${stepDefaults.max_turns}.`;
    }
    return '';
  };

  const statusValidation = (status) => {
    return !status || status.trim() === '' || status.trim() === ' ' ? 'Status is required.' : '';
  };

  const nameValidation = (name) => {
    if ((editMode || customizeMode) && agentData && agentData.name.toLowerCase() === name.toLowerCase()) {
      return ''; // Allow current name in edit mode
    }

    if (!name.trim()) {
      return 'Name is required';
    }

    if (name && allAgents.some((existingName) => existingName.toLowerCase() === name.toLowerCase())) {
      return 'Agent name already exists';
    }

    const validationMessage = getLlmIdentifierValidationMessage(name);
    return validationMessage;
  };

  const clearFieldError = (fieldName) => {
    if (errors[fieldName]) {
      setErrors({ ...errors, [fieldName]: '' });
    }
  };

  const handleSubmit = () => {
    setHasSubmitted(true);
    const isValid = validateForm();

    if (!isValid) {
      let errorMessage = 'Please fill the following fields:';
      if (errors.name) {
        errorMessage += `\n- ${errors.name}`;
      }
      if (errors.description) {
        errorMessage += `\n- ${errors.description}`;
      }
      if (errors.instructions) {
        errorMessage += `\n- ${errors.instructions}`;
      }
      if (editMode && errors.status) {
        errorMessage += `\n- ${errors.status}`;
      }

      snackbar.error(errorMessage);
      if (onSubmitEnd) {
        onSubmitEnd();
      } // Reset loading state
      return;
    }
    if (showScope && visibility === SCOPE_SELECTED_ACCOUNTS && scopeAccountIds.length === 0) {
      snackbar.error('Pick at least one account to share this agent with');
      if (onSubmitEnd) {
        onSubmitEnd();
      }
      return;
    }
    setLoading(true);
    if (onSubmitStart) {
      onSubmitStart();
    }

    const agentPayload = {
      description: description,
      name: name,
      system_prompt: instructions === loadedPrompt.shown && loadedPrompt.stored ? loadedPrompt.stored : instructions.trim(),
      system_prompt_variables: [],
      tools: tools.map((f) => f?.value || f),
      config: agentConfig(),
      // Only include rags when creating a new agent, not when updating
      ...((!editMode || customizeMode) && { rags: ragData }),
      ...(showScope && { visibility, account_ids: visibility === SCOPE_SELECTED_ACCOUNTS ? scopeAccountIds : [] }),
    };

    if (editMode && !customizeMode) {
      // Update existing custom agent
      apiAskNudgebee
        .updateAgent({
          account_id: accountId,
          agent: {
            status: status,
            id: agentData.id, // Include agent ID for update
            ...agentPayload,
          },
        })
        .then((res) => {
          const errors = res?.data?.errors || [];
          setLoading(false);
          if (onSubmitEnd) {
            onSubmitEnd();
          }
          if (errors.length > 0) {
            const errorMessage = `Failed to update Agent - ${parseHttpResponseBodyMessage(res?.data)}`;
            snackbar.error(errorMessage);
            return;
          }
          snackbar.success('Agent updated successfully');
          saveSkillsThenClose(agentData.name);
        })
        .catch((error) => {
          setLoading(false);
          if (onSubmitEnd) {
            onSubmitEnd();
          }
          snackbar.error('An error occurred while updating the agent');
          console.error('Error updating agent:', error);
        });
    } else {
      // Create new agent or customize/override system agent
      apiAskNudgebee
        .createAgent({
          // An organisation agent belongs to the tenant, not to one account.
          account_id: showScope && isOrgScope(visibility) ? '' : accountId,
          agent: agentPayload,
          override_agent: customizeMode ? true : false,
        })
        .then((res) => {
          const errors = res?.data?.errors || [];
          setLoading(false);
          if (onSubmitEnd) {
            onSubmitEnd();
          }
          if (errors.length > 0) {
            const errorMessage = `Failed to create Agent - ${parseHttpResponseBodyMessage(res?.data)}`;
            snackbar.error(errorMessage);
            return;
          }
          snackbar.success(customizeMode ? 'Custom agent created successfully. It will override the original agent.' : 'Agent created successfully');
          saveSkillsThenClose(name);
        })
        .catch((error) => {
          setLoading(false);
          if (onSubmitEnd) {
            onSubmitEnd();
          }
          snackbar.error('An error occurred while creating the agent');
          console.error('Error creating agent:', error);
        });
    }
  };

  const handleFileChange = (e) => {
    const file = e.target.files[0];
    if (file) {
      const fileExtension = file.name.split('.').pop().toLowerCase();
      const reader = new FileReader();

      reader.onload = (event) => {
        const fileContent = event.target.result;
        let processedData;
        let format;

        try {
          switch (fileExtension) {
            case 'csv': {
              // Parse CSV and convert to JSON
              const parseCSV = (csv) => {
                const lines = csv.split('\n').filter((line) => line.trim() !== '');
                if (lines.length === 0) {
                  return [];
                }

                const headers = lines[0].split(',').map((h) => h.trim());
                const result = [];

                for (let i = 1; i < lines.length; i++) {
                  const obj = {};
                  const currentline = lines[i].split(',');

                  for (let j = 0; j < headers.length; j++) {
                    obj[headers[j]] = currentline[j] ? currentline[j].trim() : '';
                  }
                  result.push(obj);
                }
                return result;
              };
              processedData = parseCSV(fileContent);
              format = 'json'; // Convert CSV to JSON format for processing
              break;
            }

            case 'json':
              // Validate and parse JSON
              processedData = JSON.parse(fileContent);
              format = 'json';
              break;

            case 'xml':
              // Keep XML as text format
              processedData = fileContent;
              format = 'xml';
              break;

            case 'txt':
              // Keep text as is
              processedData = fileContent;
              format = 'text';
              break;

            default:
              snackbar.error('Unsupported file format. Please upload CSV, JSON, XML, or TXT files.');
              return;
          }

          setRagData((prevRagData) => [
            ...prevRagData,
            {
              data: processedData,
              format: format,
              filename: file.name,
            },
          ]);

          snackbar.success(`File "${file.name}" uploaded successfully`);
        } catch (error) {
          console.error('Error processing file:', error);
          snackbar.error(`Error processing ${fileExtension.toUpperCase()} file: ${error.message}`);
        }
      };

      reader.readAsText(file);
    }
  };

  // Watch for triggerSubmit prop to execute handleSubmit
  useEffect(() => {
    if (triggerSubmit) {
      handleSubmit();
    }
  }, [triggerSubmit]);

  const stepErrors = getStepErrors();
  const stepperSteps = agentSteps.map((step, index) => ({
    id: step.id,
    label: step.title,
    sub: step.description,
    state: stepErrors[index] ? 'failed' : index === activeStep - 1 ? 'current' : 'upcoming',
  }));

  return (
    <Box sx={{ display: 'flex', height: '80vh', overflow: 'hidden', position: 'relative' }}>
      {/* Left Sidebar - Step Navigation */}
      <Box
        sx={{
          width: ds.space.mul(4, 16),
          flexShrink: 0,
          position: 'sticky',
          top: 0,
          height: '80vh',
          backgroundColor: 'var(--ds-background-100)',
          marginTop: ds.space[5],
          marginBottom: `${ds.space[5]} !important`,
          borderRadius: 'var(--ds-radius-lg)',
          overflow: 'visible',
          boxShadow: '0px 10px 15px -6px rgba(0, 0, 0, 0.1), 0px 6px 14px -5px rgba(50, 37, 93, 0.1)',
          zIndex: 1,
        }}
      >
        <Card
          variant='outlined'
          elevation='flat'
          size='sm'
          header={
            <Box sx={{ display: 'flex', alignItems: 'center', gap: 'var(--ds-space-2)' }}>
              <SafeIcon src={checklistIcon} alt='checklist' width={20} height={20} />
              Agent Setup Steps
            </Box>
          }
          sx={{ height: '100%', overflowY: 'auto' }}
        >
          <Stepper
            steps={stepperSteps}
            current={activeStep - 1}
            orientation='vertical'
            interactivity='all-clickable'
            onStepClick={(id, index) => scrollToStep(index + 1)}
          />
        </Card>
      </Box>

      {/* Main Content Area */}
      <Box
        sx={{
          flex: 1,
          overflow: 'auto',
          p: ds.space[6],
        }}
      >
        <Box display='flex' flexDirection='column' width='100%' mb={ds.space[5]} gap={ds.space[5]}>
          {/* Agent Status Card - Only in edit mode */}
          {editMode && (
            <Box ref={statusRef}>
              <FormCard title='Agent Status' number={1} columns={1} sx={getActiveStepSx(1)}>
                <FormField
                  label='Status'
                  description='Set the current operational status of the agent'
                  value={status}
                  onChange={(e) => {
                    setStatus(e.target.value);
                    clearFieldError('status');
                  }}
                  fieldType='select'
                  options={[
                    { label: 'Enabled', value: 'enabled' },
                    { label: 'Disabled', value: 'disabled' },
                    { label: 'Draft', value: 'draft' },
                  ]}
                  minWidth='350px'
                  disabled={loading}
                  required={true}
                  error={hasSubmitted ? errors.status : ''}
                />
              </FormCard>
            </Box>
          )}

          {/* Agent Identity Card */}
          <Box ref={step1Ref}>
            <FormCard
              title='Agent Identity'
              description='Enter A Unique Name For Your Agent Using Letters And Underscores Only'
              number={stepNumber('agent-identity')}
              columns={1}
              sx={getActiveStepSx(stepNumber('agent-identity'))}
            >
              <FormField
                label='Name'
                description='Enter a unique name for your agent using letters and underscores only'
                value={name}
                sx={{ width: '50%' }}
                onChange={(e) => {
                  setName(e.target.value);
                  setErrors({ ...errors, name: nameValidation(e.target.value) });
                }}
                placeholder='Enter agent name'
                required={true}
                error={errors.name}
                fieldType='textfield'
                disabled={customizeMode || loading}
              />

              <FormField
                label='Description'
                description='Provide a clear description of what this agent does and its purpose'
                value={description}
                onChange={(e) => {
                  setDescription(e.target.value);
                  clearFieldError('description');
                }}
                placeholder='Describe what this agent does'
                required={true}
                error={hasSubmitted ? errors.description : ''}
                fieldType='textarea'
                rows={4}
              />

              {showScope && (
                <OrgScopeField
                  noun='agent'
                  options={scopeOptions}
                  visibility={visibility}
                  onVisibilityChange={setVisibility}
                  accountIds={scopeAccountIds}
                  onAccountIdsChange={setScopeAccountIds}
                  disabled={loading}
                />
              )}
            </FormCard>
          </Box>

          {/* Instructions Card */}
          <Box ref={step2Ref}>
            <FormCard
              title='Instructions'
              description='Write How The Agent Works, In Markdown'
              number={stepNumber('behavior-guidelines')}
              columns={1}
              sx={getActiveStepSx(stepNumber('behavior-guidelines'))}
            >
              <FormField
                id='agent-instructions'
                label='Instructions'
                description='Headings are optional. Role, Instructions, Constraints, Tool Usage (one ### line per tool), Output Format and Examples are placed where the model expects them; anything else is kept as instructions.'
                value={instructions}
                onChange={(e) => {
                  setInstructions(e.target.value);
                  clearFieldError('instructions');
                }}
                placeholder={NEW_AGENT_PROMPT_PLACEHOLDER}
                required={true}
                fieldType='textarea'
                minRows={18}
                maxRows={40}
                maxLength={500000}
                disabled={loading}
                error={hasSubmitted ? errors.instructions : ''}
              />
              {loadedPrompt.converted && (
                <Callout
                  tone='info'
                  message={
                    instructions === loadedPrompt.shown
                      ? 'This agent was saved in the older format and is shown here as Markdown. It stays as it is unless you change the instructions.'
                      : 'Saving stores these instructions as Markdown, replacing the older format.'
                  }
                />
              )}

              <Callout
                tone='info'
                message={`Variables you can use: ${PROMPT_VARIABLES.map((v) => `{{.${v.name}}} (${v.description})`).join(
                  ', '
                )}. Another {{.name}} has no value and is refused on save; other {{ … }} text, such as a Helm or Actions snippet, is kept as written.`}
              />

              <FormField
                id='agent-answer-format'
                label='Answer format'
                description="How the agent answers. Choosing one writes the instructions' Output Format section; edit that section for a format of your own."
                value={answerFormatOf(instructions)}
                onChange={(e) => {
                  if (e.target.value !== 'custom') {
                    setInstructions(withAnswerFormat(instructions, e.target.value));
                  }
                }}
                fieldType='select'
                options={[
                  ...ANSWER_FORMATS.map((f) => ({ label: f.label, value: f.value })),
                  ...(answerFormatOf(instructions) === 'custom' ? [{ label: 'Custom (Output Format section)', value: 'custom' }] : []),
                ]}
                minWidth='350px'
                disabled={loading}
              />

              <FormField
                id='agent-max-steps'
                label='Max steps'
                description='The most steps the agent may take in one run. It can only lower the server limit, and a set value is not changed by investigation depth.'
                value={maxTurns}
                onChange={(e) => {
                  setMaxTurns(e.target.value);
                  clearFieldError('maxTurns');
                }}
                placeholder={
                  stepDefaults
                    ? `Server default: ${stepDefaults.max_turns}, or ${stepDefaults.sub_agent_max_turns} when another agent calls it`
                    : 'Server default'
                }
                fieldType='textfield'
                sx={{ width: '50%' }}
                disabled={loading}
                error={hasSubmitted ? errors.maxTurns : ''}
              />

              <FormField
                label='Model'
                description='Which of the configured models the agent runs on'
                value={modelTier}
                onChange={(e) => setModelTier(e.target.value)}
                fieldType='select'
                options={MODEL_TIER_OPTIONS}
                minWidth='350px'
                disabled={loading}
              />

              <FormField
                label='Thinking level'
                description='How much the model reasons before answering, on models that support it'
                value={thinkingLevel}
                onChange={(e) => setThinkingLevel(e.target.value)}
                fieldType='select'
                options={THINKING_LEVEL_OPTIONS}
                minWidth='350px'
                disabled={loading}
              />

              <Checkbox
                id='agent-memory'
                checked={memory}
                onChange={setMemory}
                label='Use memory'
                description='Recall what this account and conversation remembered. Off: the agent works only from its instructions and tools.'
                disabled={loading}
              />

              <Checkbox
                id='agent-read-only'
                checked={readOnly}
                onChange={setReadOnly}
                label='Read-only'
                description='Refuse the changes it would otherwise ask you to approve, including through agents it calls. It investigates and tells you what to change.'
                disabled={loading}
              />
            </FormCard>
          </Box>

          {/* Tool Selection Card */}
          <Box ref={step3Ref}>
            <FormCard
              title='Tool/Agent Selection'
              description='Configure Tools And Resources Available To Your Agent'
              number={stepNumber('tool-selection')}
              columns={1}
              sx={getActiveStepSx(stepNumber('tool-selection'))}
            >
              <FormField
                label='Tool/Agent'
                description='Select the tools and agents this agent can use for its tasks'
                value={tools.map((f) => f?.value || f)}
                onChange={(e) => {
                  setTools(e.target.value);
                  clearFieldError('tools');
                }}
                placeholder='Select Tool/Agent'
                fieldType='select'
                options={toolOptions || []}
                multiple={true}
                minWidth={'65%'}
                error={hasSubmitted ? errors.tools : ''}
              />
            </FormCard>
          </Box>

          {/* Knowledge Card */}
          {/* Skills Card */}
          {showSkills && (
            <Box ref={step4Ref}>
              <FormCard
                title='Skills'
                description='Knowledge This Agent Prioritizes Or Always Loads'
                number={stepNumber('skills')}
                columns={1}
                sx={getActiveStepSx(stepNumber('skills'))}
              >
                <AgentKnowledgeList priorities={kbPriorities} agentName={editMode ? agentData?.name : name} compact />
              </FormCard>
            </Box>
          )}

          {showKnowledge && (
            <Box ref={step5Ref}>
              <FormCard
                title='Agent Files'
                description='Upload Files Only This Agent Can Reference'
                number={stepNumber('knowledge-examples')}
                columns={1}
                sx={getActiveStepSx(stepNumber('knowledge-examples'))}
              >
                <>
                  <FormField
                    label='Upload RAG Data Files'
                    description='Upload CSV, JSON, XML, or TXT files with data the agent can reference for answering questions'
                    fieldType='custom'
                    customRender={
                      <>
                        <input
                          ref={fileInputRef}
                          type='file'
                          accept='.csv,.json,.xml,.txt'
                          onChange={handleFileChange}
                          disabled={loading}
                          style={{ display: 'none' }}
                        />
                        <Box sx={{ display: 'inline-flex' }}>
                          <Button
                            tone='secondary'
                            size='sm'
                            icon={<UploadFileIcon />}
                            onClick={() => fileInputRef.current?.click()}
                            disabled={loading}
                          >
                            Choose File
                          </Button>
                        </Box>
                      </>
                    }
                  />

                  {ragData.length > 0 && (
                    <Box
                      sx={{
                        mt: ds.space[4],
                        p: ds.space[4],
                        backgroundColor: 'var(--ds-blue-100)',
                        borderRadius: 'var(--ds-radius-lg)',
                        maxWidth: ds.space.mul(1, 105),
                        width: '100%',
                      }}
                    >
                      <Typography
                        sx={{
                          fontSize: 'var(--ds-text-small)',
                          fontWeight: 'var(--ds-font-weight-semibold)',
                          color: 'var(--ds-blue-500)',
                          mb: ds.space[2],
                        }}
                      >
                        Uploaded Files ({ragData.length}):
                      </Typography>
                      {ragData.map((file, index) => (
                        <Box key={index} sx={{ display: 'flex', alignItems: 'center', gap: ds.space[2], mb: ds.space[1] }}>
                          <Text
                            value={`• ${file.filename}`}
                            showAutoEllipsis
                            lineClamp={1}
                            sx={{
                              fontSize: 'var(--ds-text-caption)',
                              color: 'var(--ds-gray-700)',
                              flex: 1,
                              minWidth: 0,
                            }}
                          />
                          <Box
                            sx={{
                              fontSize: 'var(--ds-text-caption)',
                              color: 'var(--ds-blue-700)',
                              backgroundColor: 'var(--ds-blue-100)',
                              px: ds.space[2],
                              py: ds.space[0],
                              borderRadius: 'var(--ds-radius-sm)',
                              textTransform: 'uppercase',
                            }}
                          >
                            {file.original_format || file.format}
                          </Box>
                          <Button
                            tone='ghost'
                            size='xs'
                            icon={<CloseIcon />}
                            onClick={() => setRagData((prev) => prev.filter((_, i) => i !== index))}
                            aria-label={`Remove ${file.filename}`}
                            disabled={loading}
                          />
                        </Box>
                      ))}
                    </Box>
                  )}
                </>
              </FormCard>
            </Box>
          )}
        </Box>
      </Box>
    </Box>
  );
};

CreateAgentNew.propTypes = {
  accountId: PropTypes.string,
  handleClose: PropTypes.func,
  allAgents: PropTypes.arrayOf(PropTypes.string),
  editMode: PropTypes.bool,
  customizeMode: PropTypes.bool,
  agentData: PropTypes.object,
  triggerSubmit: PropTypes.bool,
  onSubmitStart: PropTypes.func,
  onSubmitEnd: PropTypes.func,
  scopeOptions: PropTypes.arrayOf(PropTypes.shape({ value: PropTypes.string, label: PropTypes.string })),
  initialVisibility: PropTypes.string,
};

export default CreateAgentNew;
