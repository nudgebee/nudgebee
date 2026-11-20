import KubernetesLLMResponseGenerator from '@components/llm/KubernetesLLMResponseGeneratorV2';
import PermissionDeniedContent from '@components/common/navigation/PermissionDeniedContent';
import { useRouter } from 'next/router';
import { useMemo, memo } from 'react';
import { withAccountGuard } from '@shared/AccountGuard';
import { useData } from '@context/DataContext';
import { hasPermission, hasGrantOnAccount, isGrantsOnlyUser, missingPermissionMessage } from '@lib/auth';

const AskNudgebee = memo(() => {
  const router = useRouter();

  // Memoize accountId to prevent unnecessary re-renders
  const accountId = useMemo(() => router.query.accountId, [router.query.accountId]);

  return <KubernetesLLMResponseGenerator accountId={accountId} />;
});

AskNudgebee.displayName = 'AskNudgebee';

const GuardedAskNudgebee = withAccountGuard(AskNudgebee, { hideContent: true });

// Nubi is the default landing page (`/`, the rail logo, error pages, invite and
// tenant switch all send users here). A custom-role user whose grants don't
// include `ai_conversations:Read` can't use it — the rail greys the Nubi item
// out for them and the backend refuses its chat reads — so render a
// permission-denied placeholder instead of a page they can't use (same check
// as the rail's gate in components/common/layout/index.jsx, which also
// accepts a grant bound to the account this page opens for; built-in roles
// are unaffected).
const AskNudgebeePage = (props) => {
  const router = useRouter();
  // The URL doesn't always carry accountId (e.g. the bare rail-icon landing on
  // this page) — KubernetesLLMResponseGeneratorV2 itself falls back to the
  // header's selectedCluster in that case, so this gate must check the same
  // account or it refuses a grant that the chat below would actually honour.
  const { selectedCluster } = useData();
  const accountId = router.query.accountId ?? selectedCluster?.value;
  // router.isReady first: router.query is empty on the pre-hydration render,
  // which would otherwise flash this denial before accountId is known.
  const noNubiAccess =
    router.isReady && isGrantsOnlyUser() && !hasPermission('ai_conversations', 'Read') && !hasGrantOnAccount('ai_conversations', 'Read', accountId);

  if (noNubiAccess) {
    return <PermissionDeniedContent message={missingPermissionMessage('ai_conversations:Read')} />;
  }
  return <GuardedAskNudgebee {...props} />;
};

export default AskNudgebeePage;
