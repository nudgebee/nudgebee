import {
  joinConfigArray,
  checkConditionMatch,
  shouldShowField,
  isFieldRequired,
  getSortedFieldKeys,
  buildProbeConfigValues,
  hasSavedConfigValue,
  savedConfigFlags,
  autogenValue,
  autogenFormValues,
  isBlankFormValue,
} from '../schemaForm';
import { ENCRYPTED_MASK } from '@api1/integrations/helpers';

// Loki-shaped schema: auth_type gates username/password — the live-verified
// conditional-reveal behavior this module must preserve.
const lokiConfig = {
  required: ['url'],
  properties: {
    url: { type: 'string', priority: 19 },
    auth_type: { type: 'string', priority: 18 },
    username: { type: 'string', priority: 17, show_when: { auth_type: ['basic'] }, required_when: { auth_type: ['basic'] } },
    password: { type: 'string', priority: 16, is_encrypted: true, show_when: { auth_type: ['basic'] }, required_when: { auth_type: ['basic'] } },
    hidden_field: { type: 'string', hidden: true },
  },
};

describe('checkConditionMatch', () => {
  it('matches a scalar condition by equality', () => {
    expect(checkConditionMatch('basic', 'basic')).toBe(true);
    expect(checkConditionMatch('basic', 'none')).toBe(false);
  });
  it('matches an array condition by membership', () => {
    expect(checkConditionMatch(['basic', 'bearer'], 'bearer')).toBe(true);
    expect(checkConditionMatch(['basic', 'bearer'], 'none')).toBe(false);
  });
});

describe('shouldShowField', () => {
  it('shows an unconditioned field and hides a hidden one', () => {
    expect(shouldShowField(lokiConfig, {}, 'url', lokiConfig.properties.url)).toBe(true);
    expect(shouldShowField(lokiConfig, {}, 'hidden_field', lokiConfig.properties.hidden_field)).toBe(false);
  });

  it('reveals a show_when field only when its condition holds (Loki auth None -> Basic)', () => {
    expect(shouldShowField(lokiConfig, { auth_type: 'none' }, 'username', lokiConfig.properties.username)).toBe(false);
    expect(shouldShowField(lokiConfig, { auth_type: 'basic' }, 'username', lokiConfig.properties.username)).toBe(true);
  });

  it('keeps a field hidden when its dependency is itself hidden', () => {
    const config = {
      properties: {
        parent: { type: 'string', show_when: { mode: ['advanced'] } },
        child: { type: 'string', show_when: { parent: ['on'] } },
      },
    };
    // parent is invisible (mode != advanced), so child stays hidden even
    // though formValues carries a matching parent value.
    expect(shouldShowField(config, { parent: 'on' }, 'child', config.properties.child)).toBe(false);
    expect(shouldShowField(config, { mode: 'advanced', parent: 'on' }, 'child', config.properties.child)).toBe(true);
  });

  it('survives mutually-referencing fields (recursion guard)', () => {
    const config = {
      properties: {
        a: { type: 'string', show_when: { b: ['x'] } },
        b: { type: 'string', show_when: { a: ['y'] } },
      },
    };
    expect(() => shouldShowField(config, { a: 'y', b: 'x' }, 'a', config.properties.a)).not.toThrow();
  });
});

describe('isFieldRequired', () => {
  it('always requires account_id and integration_config_name', () => {
    expect(isFieldRequired(lokiConfig, {}, 'account_id', {})).toBe(true);
    expect(isFieldRequired(lokiConfig, {}, 'integration_config_name', {})).toBe(true);
  });

  it('honours the base required array and required_when conditions', () => {
    expect(isFieldRequired(lokiConfig, {}, 'url', lokiConfig.properties.url)).toBe(true);
    expect(isFieldRequired(lokiConfig, { auth_type: 'none' }, 'username', lokiConfig.properties.username)).toBeFalsy();
    expect(isFieldRequired(lokiConfig, { auth_type: 'basic' }, 'username', lokiConfig.properties.username)).toBe(true);
  });
});

describe('getSortedFieldKeys', () => {
  it('returns visible fields sorted by priority, highest first', () => {
    expect(getSortedFieldKeys(lokiConfig, { auth_type: 'basic' })).toEqual(['url', 'auth_type', 'username', 'password']);
    expect(getSortedFieldKeys(lokiConfig, { auth_type: 'none' })).toEqual(['url', 'auth_type']);
  });
});

describe('buildProbeConfigValues', () => {
  // Datadog-shaped: two encrypted keys plus plain fields — the live-verified
  // Test Connection payload this module must keep producing.
  const ddConfig = {
    properties: {
      site: { type: 'string' },
      api_key: { type: 'string', is_encrypted: true },
      app_key: { type: 'string', is_encrypted: true },
      default_log_provider: { type: 'boolean' },
      tags: { type: 'array' },
    },
  };
  // An edited integration as integrations_list hands it over: secret values
  // blanked, has_value flags carried alongside.
  const stored = {
    integration_config_values: { api_key: '', app_key: '' },
    integration_config_has_value: { api_key: true, app_key: true },
  };

  it('excludes account/name/mapping keys and stringifies booleans', () => {
    const out = buildProbeConfigValues(
      ddConfig,
      { account_id: ['a1'], integration_config_name: 'n', account_mapping: {}, site: 'api.us5.datadoghq.com', default_log_provider: false },
      stored
    );
    expect(out.map((v) => v.name)).toEqual(['site', 'default_log_provider']);
    expect(out.find((v) => v.name === 'default_log_provider')).toEqual({
      name: 'default_log_provider',
      value: 'false',
      is_encrypted: false,
    });
  });

  it('sends untouched saved secrets as is_encrypted=true with no value (server keeps the stored one)', () => {
    const out = buildProbeConfigValues(ddConfig, { api_key: ENCRYPTED_MASK, app_key: ENCRYPTED_MASK }, stored);
    expect(out).toEqual([
      { name: 'api_key', value: '', is_encrypted: true },
      { name: 'app_key', value: '', is_encrypted: true },
    ]);
  });

  it('never sends a saved value back, even when an older response still carries one', () => {
    const legacy = { integration_config_values: { api_key: 'ciphertext-api' } };
    expect(buildProbeConfigValues(ddConfig, { api_key: ENCRYPTED_MASK }, legacy)).toEqual([{ name: 'api_key', value: '', is_encrypted: true }]);
  });

  it('does not treat a mask as kept when nothing is saved', () => {
    const none = { integration_config_values: { api_key: '' }, integration_config_has_value: { api_key: false } };
    expect(buildProbeConfigValues(ddConfig, { api_key: ENCRYPTED_MASK }, none)[0].is_encrypted).toBe(false);
  });

  it('sends a retyped secret as plaintext with is_encrypted=false', () => {
    const out = buildProbeConfigValues(ddConfig, { api_key: 'fresh-key' }, stored);
    expect(out).toEqual([{ name: 'api_key', value: 'fresh-key', is_encrypted: false }]);
  });

  it('joins arrays (including option objects) and never emits undefined values', () => {
    const out = buildProbeConfigValues(ddConfig, { tags: [{ value: 'a' }, 'b'], site: undefined }, {});
    expect(out.find((v) => v.name === 'tags').value).toBe('a,b');
    expect(out.find((v) => v.name === 'site').value).toBe('');
  });
});

describe('joinConfigArray', () => {
  it('joins plain values and {value} option objects alike', () => {
    expect(joinConfigArray(['a', { value: 'b' }, 'c'])).toBe('a,b,c');
  });
});

describe('saved config values', () => {
  it('takes has_value from list rows and falls back to the value', () => {
    expect(
      savedConfigFlags([
        { name: 'password', value: '', has_value: true },
        { name: 'username', value: 'bob' },
        { name: 'token', value: '', has_value: false },
        { value: 'nameless' },
      ])
    ).toEqual({ password: true, username: true, token: false });
    expect(savedConfigFlags(undefined)).toEqual({});
  });

  it('prefers the flag over the (blanked) value', () => {
    const editData = { integration_config_values: { password: '' }, integration_config_has_value: { password: true } };
    expect(hasSavedConfigValue(editData, 'password')).toBe(true);
    expect(hasSavedConfigValue({ integration_config_values: { password: 'x' } }, 'password')).toBe(true);
    expect(hasSavedConfigValue({ integration_config_values: { password: '' } }, 'password')).toBe(false);
    expect(hasSavedConfigValue(null, 'password')).toBe(false);
  });
});

describe('autogenFormValues', () => {
  it('sends values as strings and an untyped secret blank', () => {
    const config = { properties: { password: { is_encrypted: true }, url: {} } };
    expect(autogenFormValues(config, { url: 'https://x', password: ENCRYPTED_MASK, tls: true }, ['url', 'password', 'tls', 'missing'])).toEqual({
      url: 'https://x',
      password: '',
      tls: 'true',
      missing: '',
    });
    expect(autogenValue({ is_encrypted: true }, 'typed-secret')).toBe('typed-secret');
    expect(autogenValue({}, ENCRYPTED_MASK)).toBe(ENCRYPTED_MASK);
  });
});

// #42404: a webhook named with only spaces passed the required check and saved blank.
describe('isBlankFormValue', () => {
  it.each([[''], ['   '], ['\t\n'], [null], [undefined], [[]]])('treats %p as blank', (value) => {
    expect(isBlankFormValue(value)).toBe(true);
  });
  it.each([['a'], ['  a b  '], ['QA-189-1106 a/b'], [0], [false], [['x']]])('treats %p as filled', (value) => {
    expect(isBlankFormValue(value)).toBe(false);
  });
});
