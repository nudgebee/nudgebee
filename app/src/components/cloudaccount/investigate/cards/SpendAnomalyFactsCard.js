import React from 'react';
import LogsIcon from '@assets/investigation/logs-blue.svg';
import { canOnAccount } from '@lib/auth';
import SpendAnomalyFacts, { spendHeadline } from './SpendAnomalyFacts';

/**
 * The facts of a cloud spend anomaly, from its spend_anomaly_facts evidence:
 * what changed, where, and what the data rules in or out. A person who may
 * change the account's anomalies can mark a firing one expected from here.
 */
class SpendAnomalyFactsCard {
  constructor(data, row, index) {
    this.id = `SpendAnomalyFacts_${index}`;
    this.text = data?.additional_info?.title || 'What changed';
    this.icon = LogsIcon;
    this.resolveButton = false;
    this.insightData = [];
    this.renderContent = false;
    this.facts = data?.data;
    this.row = row;
  }

  canRenderContent = async () => {
    this.renderContent = Boolean(this.facts?.anomaly_id && this.facts?.start_date);
    // The headline is the card's line when it is closed, and what a ticket raised
    // from the event quotes for it.
    this.insightData = this.renderContent ? [{ message: spendHeadline(this.facts), severity: 'HIGH' }] : [];
    return this.renderContent;
  };

  getHighLightsData = () => this.insightData;

  getContentComponents = () => {
    const accountId = this.row?.cloud_account_id;
    // The action admits account and tenant admins and an anomalies:Write grant.
    const canMarkExpected = this.row?.status === 'FIRING' && Boolean(accountId) && canOnAccount('anomalies', 'Write', accountId);
    return [() => <SpendAnomalyFacts facts={this.facts} canMarkExpected={canMarkExpected} />];
  };
}

export default SpendAnomalyFactsCard;
