import { test, expect } from '@playwright/test';
import { islandReady } from './helpers';

// Document undo stack (#1114, ADR-0012 amendments 2026-12-16): a
// page-lifetime snapshot stack over the Document text on the authoring pages
// (/templates/new, cluster-native template detail) — ~50 entries cap,
// consecutive mutations coalesced (~500ms), redo cleared on a new edit,
// cleared on a successful save/propose. Undo affects the Document only —
// cluster state is never touched.

const FIXTURE_USER = { 'X-Harmostes-Dev-User': 'fixture-user' };

async function undoReady(page: import('@playwright/test').Page) {
  await page.waitForFunction(() => {
    const u = (window as unknown as { harmostesDocUndo?: { ready?: () => boolean } }).harmostesDocUndo;
    return !!(u && u.ready && u.ready());
  });
}

function islandText(page: import('@playwright/test').Page): Promise<string> {
  return page.evaluate(() => {
    const h = (window as unknown as { harmostesCodeIsland?: { getText?: () => string } }).harmostesCodeIsland;
    return h && h.getText ? h.getText() : '';
  });
}

test('document undo stack unit contract: coalesce, cap, redo-clear, clear', async ({ page }) => {
  await page.goto('/templates/new');
  const out = await page.evaluate(() => {
    interface Ctl {
      record(t: string): boolean;
      undo(): string | null;
      redo(): string | null;
      clear(t?: string): void;
      canUndo(): boolean;
      canRedo(): boolean;
      size(): number;
    }
    const U = (window as unknown as { HarmostesDocumentUndo: { create(o: unknown): Ctl } }).HarmostesDocumentUndo;
    const res: Record<string, unknown> = {};
    let t = 0;
    const mk = (opts: Record<string, unknown>) => U.create(Object.assign({ now: () => t }, opts));

    // A burst of mutations inside the ~500ms window is ONE undo step.
    let c = mk({ limit: 50, coalesceMs: 500 });
    c.clear('A');
    c.record('B');
    t += 100;
    c.record('C');
    res.coalescedUndo = c.undo(); // back to the pre-burst text
    res.coalescedRedo = c.redo(); // the burst's final text

    // Mutations beyond the window are separate steps.
    c = mk({ coalesceMs: 500 });
    t = 0;
    c.clear('A');
    c.record('B');
    t += 600;
    c.record('C');
    res.stepUndo1 = c.undo();
    res.stepUndo2 = c.undo();
    res.stepUndo3 = c.undo();
    res.stepRedo = c.redo();
    res.canRedoBeforeEdit = c.canRedo();
    c.record('D'); // a new edit clears the redo stack
    res.canRedoAfterEdit = c.canRedo();

    // The history is capped (~50 in production; 3 here for the assertion).
    c = mk({ limit: 3, coalesceMs: 0 });
    t = 0;
    c.clear('0');
    for (let i = 1; i <= 5; i++) {
      t += 10;
      c.record(String(i));
    }
    res.capSize = c.size();
    res.capUndo = [c.undo(), c.undo(), c.undo(), c.undo()];

    // clear empties both stacks (a successful save/propose).
    c.record('X');
    c.record('Y');
    c.clear();
    res.afterClear = [c.canUndo(), c.canRedo()];
    return res;
  });

  expect(out).toEqual({
    coalescedUndo: 'A',
    coalescedRedo: 'C',
    stepUndo1: 'B',
    stepUndo2: 'A',
    stepUndo3: null,
    stepRedo: 'B',
    canRedoBeforeEdit: true,
    canRedoAfterEdit: false,
    capSize: 3,
    capUndo: ['4', '3', '2', null],
    afterClear: [false, false],
  });
});

test('the new-template page undoes and redoes document edits', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/new');
  await islandReady(page, 'code-island', 15000);
  await undoReady(page);

  await expect(page.getByTestId('undo-button')).toBeDisabled();
  await expect(page.getByTestId('redo-button')).toBeDisabled();

  // A document mutation (the description input writes through the island).
  await page.getByTestId('new-description').fill('undo probe value');
  await expect.poll(() => islandText(page)).toContain('undo probe value');
  await expect(page.getByTestId('undo-button')).toBeEnabled();
  await expect(page.getByTestId('redo-button')).toBeDisabled();

  await page.getByTestId('undo-button').click();
  await expect.poll(() => islandText(page)).not.toContain('undo probe value');
  await expect(page.getByTestId('undo-button')).toBeDisabled();
  await expect(page.getByTestId('redo-button')).toBeEnabled();

  await page.getByTestId('redo-button').click();
  await expect.poll(() => islandText(page)).toContain('undo probe value');
  await expect(page.getByTestId('undo-button')).toBeEnabled();
  await expect(page.getByTestId('redo-button')).toBeDisabled();
});

test('the cluster-native detail page undoes and redoes inspector edits', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/scratch-template');
  await islandReady(page, 'code-island', 15000);
  await undoReady(page);

  await expect(page.getByTestId('undo-button')).toBeDisabled();
  await page.locator('input[name="agent.model"]').fill('undo-model');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');
  await expect.poll(() => islandText(page)).toContain('undo-model');
  await expect(page.getByTestId('undo-button')).toBeEnabled();

  await page.getByTestId('undo-button').click();
  await expect.poll(() => islandText(page)).not.toContain('undo-model');
  await expect.poll(() => islandText(page)).toContain('litellm/test/fixture-reviewer');
  await expect(page.getByTestId('redo-button')).toBeEnabled();

  await page.getByTestId('redo-button').click();
  await expect.poll(() => islandText(page)).toContain('undo-model');
  await expect(page.getByTestId('redo-button')).toBeDisabled();
});

test('a successful propose clears the undo stack', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.route('**/templates/pr-review/propose', async (route) => {
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ url: 'https://git.example/mr/51', branch: 'harmostes-ui/pr-review-51' }),
    });
  });
  await page.goto('/templates/pr-review');
  await islandReady(page, 'code-island', 15000);
  await undoReady(page);

  await page.locator('input[name="agent.model"]').fill('propose-clears-undo');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');
  await expect(page.getByTestId('undo-button')).toBeEnabled();

  await page.getByTestId('propose-button').click();
  await expect(page.getByTestId('propose-status')).toContainText('merge request opened on branch harmostes-ui/pr-review-51');
  await expect(page.getByTestId('undo-button')).toBeDisabled();
  await expect(page.getByTestId('redo-button')).toBeDisabled();
});

test('a successful save clears the undo stack (fresh page, disabled buttons)', async ({ page }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/scratch-template');
  await islandReady(page, 'code-island', 15000);
  await undoReady(page);

  await page.locator('input[name="agent.model"]').fill('save-clears-undo');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');
  await expect(page.getByTestId('undo-button')).toBeEnabled();

  await Promise.all([page.waitForEvent('load'), page.getByTestId('save-button').click()]);
  await islandReady(page, 'code-island', 15000);
  await undoReady(page);
  await expect(page.getByTestId('undo-button')).toBeDisabled();
  await expect(page.getByTestId('redo-button')).toBeDisabled();
  await expect.poll(() => islandText(page)).toContain('save-clears-undo');

  // Restore the fixture world's scratch-template model.
  await page.locator('input[name="agent.model"]').fill('litellm/test/fixture-reviewer');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');
  await Promise.all([page.waitForEvent('load'), page.getByTestId('save-button').click()]);
  await islandReady(page, 'code-island', 15000);
});
