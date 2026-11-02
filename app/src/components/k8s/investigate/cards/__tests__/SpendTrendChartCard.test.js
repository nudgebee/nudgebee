import SpendTrendChartCard from '../SpendTrendChartCard';

const trend = (amounts) => ({
  type: 'table',
  data: { table_name: 'Daily Spend Trend', headers: ['Date', 'Amount'], rows: amounts.map((a, i) => [`2026-10-0${i + 1}`, a]) },
});

describe('SpendTrendChartCard', () => {
  it('reads amounts in any billing currency, not just dollars', async () => {
    const card = new SpendTrendChartCard(trend(['$1,234.50', '₹2433.26', 'EUR 12.00']), 0);

    expect(await card.canRenderContent()).toBe(true);
    expect(card.amounts).toEqual([1234.5, 2433.26, 12]);
  });

  it('keeps a credit negative and charts a missing amount as zero', async () => {
    const card = new SpendTrendChartCard(trend(['-$5.00', undefined]), 0);

    await card.canRenderContent();
    expect(card.amounts).toEqual([-5, 0]);
  });
});
