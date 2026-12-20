// Editing-arc slice 1 (#1111, ADR-0012 amendments 2026-12-16): the
// provenance classes — cluster-native (ui-authored, human-driven, saved as
// a CR write) vs repo-delivered (Flux-owned, agentic-driven, the MR-bridge
// propose escape hatch) — and the cluster-native save flow through the real
// page: edit via the inspector → Save → reload shows the new spec.
import { test, expect } from '@playwright/test';
import { islandReady } from './helpers';

const FIXTURE_USER = { 'X-Harmostes-Dev-User': 'fixture-user' };

test('template library shows the provenance class chip per template', async ({ page }) => {
  await page.goto('/templates');

  const repoRow = page.locator('[data-testid="tpl-table"] tbody tr').filter({ hasText: 'pr-review' }).first();
  await expect(repoRow.getByTestId('tpl-provenance')).toHaveText('repo: golden-owner/golden-repo');
  await expect(repoRow.getByTestId('tpl-provenance')).toHaveAttribute('data-provenance', 'repo-delivered');

  const clusterRow = page.locator('[data-testid="tpl-table"] tbody tr').filter({ hasText: 'scratch-template' }).first();
  await expect(clusterRow.getByTestId('tpl-provenance')).toHaveText('ui-authored');
  await expect(clusterRow.getByTestId('tpl-provenance')).toHaveAttribute('data-provenance', 'cluster-native');
});

test('repo-delivered template keeps the propose escape hatch and no in-cluster save', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/pr-review');

  await expect(page.getByTestId('provenance-chip')).toHaveText('repo: golden-owner/golden-repo');
  await expect(page.getByTestId('propose-panel')).toBeVisible();
  await expect(page.getByTestId('save-panel')).toHaveCount(0);
  // #1112: Test and Export are cluster-native affordances only — a
  // repo-delivered template already lives in its repository.
  await expect(page.getByTestId('test-panel')).toHaveCount(0);
  await expect(page.getByTestId('export-panel')).toHaveCount(0);
  await expect(page.getByTestId('code-island')).toHaveAttribute('data-readonly', 'true');
});

test('cluster-native template saves straight to the cluster', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/scratch-template');
  await islandReady(page, 'code-island', 15000);

  // The class surface: ui-authored chip, save panel, editable island, no
  // propose panel.
  await expect(page.getByTestId('provenance-chip')).toHaveText('ui-authored');
  await expect(page.getByTestId('save-panel')).toBeVisible();
  await expect(page.getByTestId('propose-panel')).toHaveCount(0);
  await expect(page.getByTestId('code-island-editable')).toBeVisible();
  // #1112: the cluster-native affordance set is Save / Test / Export; the
  // export panel names the configured document-mode template source.
  await expect(page.getByTestId('test-panel')).toBeVisible();
  await expect(page.getByTestId('export-panel')).toBeVisible();
  await expect(page.getByTestId('export-source')).toContainText('github:golden-owner/golden-repo');

  // Edit via the inspector (structured form → document mutation), save, and
  // land back on a reloaded page showing the persisted spec.
  await page.locator('input[name="agent.model"]').fill('e2e-saved-model');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');

  await Promise.all([page.waitForEvent('load'), page.getByTestId('save-button').click()]);
  const reloaded = await islandReady(page, 'code-island', 15000);

  // The reloaded page renders the saved spec from the CR; server-owned
  // labels survived (the provenance chip is still there).
  await expect(page.getByTestId('provenance-chip')).toHaveText('ui-authored');
  await expect(reloaded.locator('.view-lines')).toContainText('e2e-saved-model');

  // Restore the fixture world to its seeded value (one shared world across
  // the suite — the same document, saved again with the fresh RV).
  await page.locator('input[name="agent.model"]').fill('litellm/test/fixture-reviewer');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');
  await Promise.all([page.waitForEvent('load'), page.getByTestId('save-button').click()]);
  const restored = await islandReady(page, 'code-island', 15000);
  await expect(restored.locator('.view-lines')).toContainText('litellm/test/fixture-reviewer');
});

test('a stale save conflict surfaces the reload hint', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.route('**/templates/scratch-template/save', async (route) => {
    await route.fulfill({
      status: 409,
      contentType: 'text/plain',
      body: 'Template "scratch-template" changed since this page loaded — reload to see the current revision, then re-apply your edit',
    });
  });
  await page.goto('/templates/scratch-template');
  await islandReady(page, 'code-island', 15000);
  await page.locator('input[name="agent.model"]').fill('conflict-probe');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');

  await page.getByTestId('save-button').click();
  await expect(page.getByTestId('save-status')).toContainText('rejected:');
  await expect(page.getByTestId('save-status')).toContainText('changed since this page loaded');
});

test('cluster-native export posts to the export route and links the MR', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  let method = '';
  await page.route('**/templates/scratch-template/export', async (route) => {
    method = route.request().method();
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ url: 'https://git.example/mr/88', branch: 'harmostes-ui/export-scratch-template-88' }),
    });
  });
  await page.goto('/templates/scratch-template');
  await islandReady(page, 'code-island', 15000);
  await expect(page.getByTestId('export-source')).toContainText('github:golden-owner/golden-repo');
  await page.getByTestId('export-button').click();
  await expect(page.getByTestId('export-status')).toContainText('merge request opened on branch harmostes-ui/export-scratch-template-88');
  await expect(page.getByTestId('export-link')).toHaveAttribute('href', 'https://git.example/mr/88');
  expect(method).toBe('POST');
});

test('a rejected export surfaces the reason', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.route('**/templates/scratch-template/export', async (route) => {
    await route.fulfill({ status: 409, body: 'templates/scratch-template/template.yaml already exists on the source — the template is already in the repository' });
  });
  await page.goto('/templates/scratch-template');
  await islandReady(page, 'code-island', 15000);
  await page.getByTestId('export-button').click();
  await expect(page.getByTestId('export-status')).toContainText('rejected:');
  await expect(page.getByTestId('export-status')).toContainText('already exists');
});
