import { test, expect } from '@playwright/test';
import { islandReady } from './helpers';

// Revision revert (#1114, ADR-0012 amendments 2026-12-16): a saved
// cluster-native template's state undoes by writing a prior recorded
// revision's spec back as the new head — a new CR write appending a
// revision (the recorded history is never rewritten). The action rides the
// existing ?rev=N switcher: selecting a historical revision offers "Revert
// to rN"; the head and repo-delivered templates offer nothing.

const FIXTURE_USER = { 'X-Harmostes-Dev-User': 'fixture-user' };

test('a cluster-native historical revision reverts to a new head and restores', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);

  // r1 of the fixture scratch-template (the "fixture r1" shape).
  await page.goto('/templates/scratch-template?rev=1');
  await islandReady(page, 'code-island', 15000);
  await expect(page.getByTestId('revert-panel')).toBeVisible();
  await expect(page.getByTestId('revert-button')).toHaveAttribute('data-rev', '1');

  await Promise.all([
    page.waitForURL(/\/templates\/scratch-template$/),
    page.getByTestId('revert-button').click(),
  ]);
  await islandReady(page, 'code-island', 15000);

  // The reverted spec is now the live head; the history grew by a revision
  // (r1, r2, new head) — nothing was rewritten.
  await expect(page.locator('.tpl-detail-desc')).toContainText('Cluster-native scratch template (fixture r1)');
  await expect(page.getByTestId('rev-switch-option')).toHaveCount(3);
  await expect(page.getByTestId('revert-panel')).toHaveCount(0);

  // Restore the fixture world: revert back to r2's spec (the original head).
  await page.goto('/templates/scratch-template?rev=2');
  await islandReady(page, 'code-island', 15000);
  await expect(page.getByTestId('revert-button')).toHaveAttribute('data-rev', '2');
  await Promise.all([
    page.waitForURL(/\/templates\/scratch-template$/),
    page.getByTestId('revert-button').click(),
  ]);
  await islandReady(page, 'code-island', 15000);
  await expect(page.locator('.tpl-detail-desc')).toContainText('Cluster-native scratch template (fixture, ui-authored)');
  await expect(page.getByTestId('rev-switch-option')).toHaveCount(2);
});

test('repo-delivered historical revisions offer no revert action', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/pr-review?rev=1');
  await islandReady(page, 'code-island', 15000);
  await expect(page.getByTestId('rev-historical')).toBeVisible();
  await expect(page.getByTestId('revert-panel')).toHaveCount(0);
  await expect(page.getByTestId('revert-button')).toHaveCount(0);
});
