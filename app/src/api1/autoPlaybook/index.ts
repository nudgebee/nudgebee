/**
 * TODO: Remove this entire module when the remaining components1/runbooks/ files
 * (BlockWithHeading.tsx, RunbookTargetResource.tsx, styles.ts) are migrated and deleted.
 * Runbook functionality has been replaced by Workflows.
 * This module is kept for backward compatibility with existing executions.
 */
import apiAccount from '@api1/account';
import { queryGraphQL } from '@lib/HttpService';

export const SINGLE_CONFIG_UPDATE_AUTO_PILOT = `
mutation singleConfigUpdateAuotPilot($data: autooptimize_update!) {
  autoOptimize_update_one: autooptimize_update(arg1: $data) {
    id
  }
}`;

const apiAutoPlaybook = {
  async singleConfigUpdateAuotPilot(data?: any) {
    const response = await queryGraphQL(SINGLE_CONFIG_UPDATE_AUTO_PILOT, 'singleConfigUpdateAuotPilot', {
      data: data,
    });
    return {
      data: response?.data?.data?.autoOptimize_update_one?.id,
      errors: response?.data?.errors,
    };
  },
  async listSlackChannels(platforms: string) {
    const res: any = await apiAccount.getNotificationChannelList(platforms);
    return res?.data || [];
  },
  async listMSTeamsChannels(platforms: string) {
    const res: any = await apiAccount.getNotificationChannelList(platforms);
    return res?.data || [];
  },
};

export default apiAutoPlaybook;
