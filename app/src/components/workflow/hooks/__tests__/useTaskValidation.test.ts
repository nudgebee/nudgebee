import { validateTaskData, TCP_PORT_ERROR } from '../useTaskValidation';

// Mirrors the network.tcp input schema served by runbook-server (tcp_task.go).
const definitions = [
  {
    name: 'network.tcp',
    input_schema: {
      host: { type: 'string', required: true },
      port: { type: 'string', required: true },
      timeout: { type: 'string', required: false, default: '5s' },
    },
  },
];

const validateTcpPort = (port: any) => validateTaskData('network.tcp', { host: 'example.com', port }, definitions);

describe('validateTaskData — network.tcp port', () => {
  it.each(['443x', '0', '65536', '-1', '44.3', '4 43', '1abc'])('rejects %p before the task runs', (port) => {
    const result = validateTcpPort(port);
    expect(result.isValid).toBe(false);
    expect(result.errors.port).toBe(TCP_PORT_ERROR);
  });

  it.each(['443', ' 443 ', '+443', '1', '65535', 'https', 'ssh', 'http-alt', '{{ steps.lookup.output.port }}'])('accepts %p', (port) => {
    const result = validateTcpPort(port);
    expect(result.isValid).toBe(true);
    expect(result.errors.port).toBeUndefined();
  });

  it('keeps the required message for an empty port', () => {
    expect(validateTcpPort('').errors.port).toBe('port is required');
  });

  it('leaves a port field on other tasks alone', () => {
    const other = [{ name: 'other.task', input_schema: { port: { type: 'string', required: true } } }];
    expect(validateTaskData('other.task', { port: '443x' }, other).isValid).toBe(true);
  });
});

// Mirrors the notifications.email input schema served by runbook-server (email.go).
const emailDefinitions = [
  {
    name: 'notifications.email',
    input_schema: {
      recipients: { type: 'array', required: true },
      cc: { type: 'array', required: false },
      subject: { type: 'string', required: true },
      body: { type: 'string', required: true },
      reply_to: { type: 'string', required: false },
    },
  },
];

const validateEmail = (fields: Record<string, any>) =>
  validateTaskData('notifications.email', { subject: 's', body: 'b', ...fields }, emailDefinitions);

describe('validateTaskData — email addresses', () => {
  it.each([[['{{ Inputs.email_recipients }}']], [['{{ LoopItem.message.email }}', 'ops@example.com']], ['{{ Inputs.email_recipients }}']])(
    'accepts template expressions in recipients: %p',
    (recipients) => {
      const result = validateEmail({ recipients });
      expect(result.isValid).toBe(true);
      expect(result.errors.recipients).toBeUndefined();
    }
  );

  it('still rejects a typed address that is not an email', () => {
    const result = validateEmail({ recipients: ['{{ Inputs.email_recipients }}', 'not-an-email'] });
    expect(result.isValid).toBe(false);
    expect(result.errors.recipients).toBe('"not-an-email" is not a valid email address');
  });
});
