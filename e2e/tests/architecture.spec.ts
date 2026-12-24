// E2E scenario — the architecture views (#1138): the landing rows, the
// staleness chip (served vs latest ingested + watching-workflow state),
// the scope page's path entry, the ordered step list of a directed path,
// and the honest no-path state. The fixture seeds one real code-graph
// scope through the store's production Open path.
import { test, expect } from '@playwright/test';
import { READER, WRITER } from './helpers';

const SCOPE = 'codegraph-acme-widget-abc1234def0';

test('architecture: landing lists the fixture graph with a staleness chip', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto('/architecture');

  await expect(page.getByTestId('arch-repo-table')).toBeVisible();
  const row = page.getByTestId(`arch-repo-row-${SCOPE}`);
  await expect(row).toBeVisible();
  await expect(row.getByTestId('arch-repo-stamp')).toContainText('acme/widget');
  await expect(row.getByTestId('arch-staleness-chip')).toContainText('latest ingested');
  await expect(row.getByTestId('arch-staleness-state')).not.toBeEmpty();

  await row.getByTestId('arch-scope-name').click();
  await expect(page).toHaveURL(new RegExp(`/architecture/${SCOPE}$`));
});

test('architecture: scope page shows census, staleness chip and the path entry', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto(`/architecture/${SCOPE}`);

  await expect(page.getByTestId('arch-census-table')).toBeVisible();
  await expect(page.getByTestId('arch-edge-census-row-matched-route')).toBeVisible();
  await expect(page.getByTestId('arch-staleness-chip')).toContainText('served');
  await expect(page.getByTestId('arch-staleness-latest')).toContainText('abc1234def0');

  await page.getByTestId('arch-path-from').fill('module-src');
  await page.getByTestId('arch-path-to').fill('route-/api/orders/list');
  await page.getByTestId('arch-path-submit').click();

  await expect(page.getByTestId('arch-path-steps')).toBeVisible();
  await expect(page.getByTestId('arch-path-step')).toHaveCount(1);
  await expect(page.getByTestId('arch-path-step')).toContainText('matched-route');
  await expect(page.getByTestId('arch-path-step')).toContainText('src/routes/orders.js:8');
});

test('architecture: the path view states an honest no-path answer', async ({ page }) => {
  await page.setExtraHTTPHeaders(WRITER);
  await page.goto(
    `/architecture/${SCOPE}/path?from=${encodeURIComponent('route-/api/orders/list')}&to=module-src`,
  );

  await expect(page.getByTestId('arch-path-empty')).toBeVisible();
  await expect(page.getByTestId('arch-path-note')).toContainText('no directed path');
});

test('architecture: the entity dossier links into the path view', async ({ page }) => {
  await page.setExtraHTTPHeaders(READER);
  await page.goto(`/knowledge/${SCOPE}/entities/${encodeURIComponent('module-src')}`);

  const form = page.getByTestId('arch-path-form');
  await expect(form).toBeVisible();
  await page.getByTestId('arch-path-to').fill('route-/api/orders/list');
  await page.getByTestId('arch-path-submit').click();
  await expect(page.getByTestId('arch-path-steps')).toBeVisible();
});
