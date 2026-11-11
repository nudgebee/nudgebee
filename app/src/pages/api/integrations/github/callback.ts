import crypto from 'crypto';
import type { NextApiRequest, NextApiResponse } from 'next';

import { generateGithubAppJwt, getRequestId, sendAuthenticationError } from '@utils/apiUtils';
import { tryBypassGraphQL } from '@lib/rpcGateway';
import { decodeIdentityState, encodeIdentityState } from '@lib/integrationState';
import { resolveRequestAuth } from '@lib/sessionToken';
import { getAppBaseUrl } from '@lib/externalUrls';
import { resolveOrigin } from '@pages/api/integrations/github/install';

export const CREATE_INTEGRATION = `
mutation CreateIntegration($object: ticket_integration_create_config_input!, $githubUserToken: String) {
  ticket_integration_create_config(object: $object, github_user_token: $githubUserToken) {
    id
  }
}
`;

// Error codes the GitHub modal turns into a message.
export type GithubConnectError =
  | 'failed_to_add_github_account'
  | 'github_app_oauth_not_configured'
  | 'github_installation_not_accessible'
  | 'github_install_pending_approval';

function oauthClient(): { clientId: string; clientSecret: string } | null {
  const clientId = process.env.GITHUB_APP_CLIENT_ID;
  const clientSecret = process.env.GITHUB_APP_CLIENT_SECRET;
  return clientId && clientSecret ? { clientId, clientSecret } : null;
}

async function fetchInstallation(installationId: string) {
  const jwt = generateGithubAppJwt();
  const res = await fetch(`https://api.github.com/app/installations/${installationId}`, {
    headers: {
      Authorization: `Bearer ${jwt}`,
      Accept: 'application/vnd.github+json',
    },
  });

  if (!res.ok) {
    throw new Error(`Failed to fetch installation: ${res.status} ${res.statusText}`);
  }

  return (await res.json()) as { id: number; account: { login: string } };
}

// Exchange the authorization code for a user access token of our App. The
// token only proves which installations this GitHub user can access.
async function exchangeCode(client: { clientId: string; clientSecret: string }, code: string): Promise<string> {
  const res = await fetch('https://github.com/login/oauth/access_token', {
    method: 'POST',
    headers: { Accept: 'application/json', 'Content-Type': 'application/json' },
    body: JSON.stringify({ client_id: client.clientId, client_secret: client.clientSecret, code }),
  });
  const body = (await res.json().catch(() => ({}))) as { access_token?: string; error?: string };
  if (!res.ok || !body.access_token) {
    throw new Error(`GitHub code exchange failed: ${res.status} ${body.error ?? ''}`.trim());
  }
  return body.access_token;
}

// Best effort: the token has done its job once the integration is saved.
async function revokeToken(client: { clientId: string; clientSecret: string }, token: string): Promise<void> {
  try {
    const basic = Buffer.from(`${client.clientId}:${client.clientSecret}`).toString('base64');
    await fetch(`https://api.github.com/applications/${encodeURIComponent(client.clientId)}/token`, {
      method: 'DELETE',
      headers: { Authorization: `Basic ${basic}`, Accept: 'application/vnd.github+json', 'Content-Type': 'application/json' },
      body: JSON.stringify({ access_token: token }),
    });
  } catch (error) {
    console.warn('GitHub user token revoke failed', error);
  }
}

function generateTraceparent(): string {
  const version = Buffer.alloc(1).toString('hex');
  const traceId = crypto.randomBytes(16).toString('hex');
  const id = crypto.randomBytes(8).toString('hex');
  return `${version}-${traceId}-${id}-01`;
}

function queryParam(value: string | string[] | undefined): string {
  return (Array.isArray(value) ? value[0] : value) || '';
}

// Render the popup-closing page. The Content-Type header is required: without
// it the browser shows the markup as plain text instead of running the script,
// so the popup never posts its result back nor closes. Values are embedded via
// JSON.stringify so they're correctly quoted/escaped inside the inline script.
function sendPopupResult(res: NextApiResponse, origin: string, success: boolean, error: GithubConnectError = 'failed_to_add_github_account'): void {
  const message = success ? { type: 'GITHUB_AUTH_SUCCESS' } : { type: 'GITHUB_AUTH_ERROR', error };
  const fallbackHref = success ? origin : `${origin}?error=${error}`;
  res.setHeader('Content-Type', 'text/html; charset=utf-8').send(`
    <html lang="en">
      <body>
        <script>
          if (window.opener) {
            window.opener.postMessage(${JSON.stringify(message)}, ${JSON.stringify(origin)});
            window.close();
          } else {
            window.location.href = ${JSON.stringify(fallbackHref)};
          }
        </script>
      </body>
    </html>
  `);
}

// GitHub sends the user here twice. After the App is installed (setup URL) it
// carries installation_id, which anyone can edit, so we send the user on to
// authorize our App. GitHub then returns a code, and ticket-server links the
// installation only if that GitHub user can access it.
export default async function handler(req: NextApiRequest, res: NextApiResponse) {
  const requestId = getRequestId(req);

  try {
    // Tenant is authoritative from the installer's own session, never the
    // redirect. The signed `state` is a CSRF token: it must decrypt and its
    // tenant must match the session.
    const auth = await resolveRequestAuth(req);
    const tenantId = ((auth?.jwt?.tenant as { id?: string } | undefined)?.id as string) || null;
    if (!auth?.jwt || !tenantId) {
      return sendAuthenticationError(res);
    }
    const signed = await decodeIdentityState(req.query.state);
    if (!signed || signed.tenant_id !== tenantId) {
      return res.status(400).json({ error: 'invalid_state', description: 'State missing, expired, or tenant mismatch' });
    }
    const jwt = auth.jwt;
    const clientAuthorization = auth.token ? `Bearer ${auth.token}` : undefined;
    const origin = getAppBaseUrl();

    // GitHub returns `error` (e.g. access_denied) when the user cancels authorize.
    if (queryParam(req.query.error)) {
      return sendPopupResult(res, origin, false);
    }

    const installationId = signed.installation_id || queryParam(req.query.installation_id);
    if (!installationId) {
      // A member who may not install the App only requested it; an org owner approves it on GitHub.
      if (queryParam(req.query.setup_action) === 'request') {
        return sendPopupResult(res, origin, false, 'github_install_pending_approval');
      }
      throw new Error('Missing installation_id from GitHub callback');
    }
    if (!/^\d+$/.test(installationId)) {
      throw new Error(`Invalid installation_id: ${installationId}`);
    }

    const client = oauthClient();
    if (!client) {
      console.error('GitHub App connect refused: GITHUB_APP_CLIENT_ID / GITHUB_APP_CLIENT_SECRET are not set', { requestId });
      return sendPopupResult(res, origin, false, 'github_app_oauth_not_configured');
    }

    const code = queryParam(req.query.code);
    if (!code) {
      const state = await encodeIdentityState({ tenant_id: signed.tenant_id, user_email: signed.user_email, installation_id: installationId });
      const redirectUri = `${resolveOrigin(req)}/api/integrations/github/callback`;
      const authorizeUrl =
        `https://github.com/login/oauth/authorize?client_id=${encodeURIComponent(client.clientId)}` +
        `&redirect_uri=${encodeURIComponent(redirectUri)}&state=${encodeURIComponent(state)}`;
      return res.redirect(authorizeUrl);
    }

    const githubUserToken = await exchangeCode(client, code);
    try {
      const installation = await fetchInstallation(installationId);
      const result = await tryBypassGraphQL({
        query: CREATE_INTEGRATION,
        variables: {
          object: {
            name: installation.account.login,
            url: 'api.github.com',
            username: installation.account.login,
            password: installation.id.toString(),
            tool: 'github',
            auth_type: 'application',
          },
          githubUserToken,
        },
        jwt,
        clientAuthorization,
        traceparent: generateTraceparent(),
        requestId,
      });

      if (!result.handled) {
        throw new Error(`Error saving github app integration: ${result.reason}`);
      }

      const data = result.body.data as { ticket_integration_create_config?: { id?: string } } | null;
      const integrationCreated = data?.ticket_integration_create_config?.id;

      // Fail closed: report success only when the ticket-server returned an id.
      if (!integrationCreated) {
        const errors = (result.body.errors || []) as Array<{ extensions?: { upstream?: { status?: number } } }>;
        const notAccessible = errors.some((e) => e.extensions?.upstream?.status === 403);
        console.error('GitHub integration not created', { requestId, installationId, notAccessible });
        return sendPopupResult(res, origin, false, notAccessible ? 'github_installation_not_accessible' : 'failed_to_add_github_account');
      }

      return sendPopupResult(res, origin, true);
    } finally {
      await revokeToken(client, githubUserToken);
    }
  } catch (error: any) {
    console.error('GitHub callback error:', error);
    res.status(500).json({
      error: 'Internal Server Error',
      requestId,
    });
  }
}
