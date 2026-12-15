// E2E scenario — the knowledge read views (KS-4, ADR-0028 §6): scopes
// table, per-scope entity list, entity dossier (facts + decision record +
// relations), and the conflict queue. Read-only by construction — the
// fixture seeds one real scope through the store's production path, and
// these specs only read it (READER identity, like the other reference
// surfaces). The sidebar marks Knowledge active on every one of them.
import { test, expect } from '@playwright/test';
import { READER } from './helpers';

const SCOPE = 'wiki-harmostes';

test('knowledge: nav entry and the scopes table render the fixture scope', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto('/knowledge');

  // First-class in the nav (like Templates), and active on this page.
  await expect(page.locator('.ds-sidebar-link--active')).toContainText('Knowledge');

  const table = page.getByTestId('knowledge-scope-table');
  await expect(table).toBeVisible();
  const nameCell = page.getByTestId('knowledge-scope-name').filter({ hasText: SCOPE });
  await expect(nameCell).toHaveCount(1);
  await nameCell.click();
  await expect(page).toHaveURL(new RegExp(`/knowledge/${SCOPE}$`));
});

test('knowledge: the scope page lists the seeded entities', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto(`/knowledge/${SCOPE}`);

  const table = page.getByTestId('knowledge-entity-table');
  await expect(table).toBeVisible();
  for (const id of ['wiki/Home', 'wiki/Cilium', 'concept/nat']) {
    await expect(table.getByTestId('knowledge-entity-id').filter({ hasText: id })).toHaveCount(1);
  }
});

test('knowledge: the dossier shows facts, the decision record, and relations', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto(`/knowledge/${SCOPE}/entities/wiki%2FCilium`);

  await expect(page.getByTestId('knowledge-dossier')).toBeVisible();
  // The adjudicated predicate's durable record (wiki outranks enriched).
  await expect(page.getByTestId('knowledge-record-banner')).toContainText('origin-rank');
  // FactsFor returns every lifecycle status: winner current, loser superseded.
  const facts = page.getByTestId('knowledge-fact-table');
  await expect(facts).toBeVisible();
  await expect(facts.locator('tbody tr')).toHaveCount(2);
  await expect(facts.locator('tbody tr').filter({ hasText: 'full-SNAT' })).toContainText('current');
  await expect(facts.locator('tbody tr').filter({ hasText: 'gateway-SNAT' })).toContainText('superseded');
  // Both directions render: links ← Home, describes → concept/nat.
  await expect(page.getByTestId('knowledge-relation-in-table')).toBeVisible();
  await expect(page.getByTestId('knowledge-relation-out-table')).toBeVisible();
});

test('knowledge: the conflict queue shows exactly the seeded ties', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto(`/knowledge/${SCOPE}/conflicts`);

  const table = page.getByTestId('knowledge-conflict-table');
  await expect(table).toBeVisible();
  // The ambiguous tie: two same-class facts, no effectiveAt — both rows,
  // and nothing else (the store's queue is exact, not a sample).
  await expect(table.locator('tbody tr')).toHaveCount(2);
  await expect(table.locator('tbody tr').filter({ hasText: 'team-a' })).toHaveCount(1);
  await expect(table.locator('tbody tr').filter({ hasText: 'team-b' })).toHaveCount(1);
  // Read-only by design: the page says resolution ships with KS-8.
  await expect(page.locator('body')).toContainText('conflict-resolution workflow (KS-8)');
});
