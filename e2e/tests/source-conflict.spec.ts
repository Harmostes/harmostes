import { test, expect } from '@playwright/test';
import { islandReady } from './helpers';

// Base Revision conflict contract (#1113, ADR-0012 amendments 2026-12-16):
// the page records the forge blob SHAs of the files it renders at editor
// load; the propose request carries them; a source file that moved in
// between is a 409 the page renders as a conflict panel with the
// current-vs-base diff and the two ruled resolutions — Re-apply (the user's
// path-addressed edits spliced onto the new file) and Force (the whole
// document applied anyway). The fixture world serves golden-owner/golden-repo
// from its in-process forge, so this spec drives the REAL server routes; the
// fixture-only /__fixture/forge/* seams mutate the file between load and
// propose and read back what the proposal committed.

const FIXTURE_USER = { 'X-Harmostes-Dev-User': 'fixture-user' };
const FORGE_FILE_API = '/__fixture/forge/file';

type ProposeBody = { document: string; baseSha?: string; baseDocument?: string; resolve?: string };

// mutateForgeFile replaces main's template.yaml content through the fixture
// seam and returns the previous content (for restore).
async function mutateForgeFile(
  request: import('@playwright/test').APIRequestContext,
  transform: (content: string) => string,
): Promise<string> {
  const cur = await request.get(`${FORGE_FILE_API}?path=template.yaml`);
  expect(cur.ok()).toBeTruthy();
  const { content } = (await cur.json()) as { content: string };
  const next = transform(content);
  expect(next).not.toBe(content);
  const put = await request.post(FORGE_FILE_API, { data: { path: 'template.yaml', content: next } });
  expect(put.ok()).toBeTruthy();
  return content;
}

async function restoreForgeFile(request: import('@playwright/test').APIRequestContext, content: string) {
  const put = await request.post(FORGE_FILE_API, { data: { path: 'template.yaml', content } });
  expect(put.ok()).toBeTruthy();
}

test('a moved source renders the conflict panel and Re-apply splices onto the new file', async ({ page, request }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  const proposeBodies: ProposeBody[] = [];
  page.on('request', (req) => {
    if (req.method() === 'POST' && req.url().includes('/templates/pr-review/propose')) {
      try {
        proposeBodies.push(req.postDataJSON() as ProposeBody);
      } catch {
        /* ignore non-JSON */
      }
    }
  });

  await page.goto('/templates/pr-review');
  await islandReady(page, 'code-island', 15000);
  // Editor load records the Base Revision (the forge blob SHAs it renders).
  await page.waitForFunction(() => (window as unknown as { harmostesProposeBase?: { document?: string } }).harmostesProposeBase?.document);
  const base = await page.evaluate(
    () => (window as unknown as { harmostesProposeBase: { path: string; document: string; files: Record<string, string> } }).harmostesProposeBase,
  );
  expect(base.path).toBe('template.yaml');
  expect(base.document).toBeTruthy();
  expect(base.files['tasks/pr-review.txt']).toBeTruthy();

  // The upstream move: main's template.yaml changes description AND model
  // while the editor is open.
  const original = await mutateForgeFile(request, (c) =>
    c
      .replace('description: PR review', 'description: UPSTREAM PR review')
      .replace('model: litellm/test/fixture-reviewer', 'model: upstream-model'),
  );

  try {
    // The user edits only the model (an unsaved inspector edit).
    await page.locator('input[name="agent.model"]').fill('proposed-model');
    await page.getByTestId('inspector-apply').click();
    await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');

    // Propose: the carried Base Revision is stale → 409 → conflict panel.
    await page.getByTestId('propose-button').click();
    await expect(page.getByTestId('conflict-panel')).toBeVisible();
    await expect(page.getByTestId('conflict-heading')).toContainText('template.yaml');
    await expect(page.getByTestId('conflict-diff').first()).toContainText('upstream-model');
    await expect(page.getByTestId('conflict-diff').first()).toContainText('litellm/test/fixture-reviewer');
    await expect(page.getByTestId('conflict-reapply')).toBeVisible();
    await expect(page.getByTestId('conflict-force')).toBeVisible();
    expect(proposeBodies).toHaveLength(1);
    expect(proposeBodies[0].baseSha).toBe(base.document);
    expect(proposeBodies[0].resolve).toBeUndefined();

    // Re-apply: the user's model edit splices onto the new file; the
    // upstream description change on an untouched path survives.
    await page.getByTestId('conflict-reapply').click();
    await expect(page.getByTestId('propose-status')).toContainText('merge request opened on branch harmostes-ui/pr-review-');
    await expect(page.getByTestId('propose-link')).toHaveAttribute('href', /golden-owner\/golden-repo\/pull\//);
    expect(proposeBodies).toHaveLength(2);
    expect(proposeBodies[1].resolve).toBe('reapply');

    const commit = await request.get('/__fixture/forge/last-commit');
    expect(commit.ok()).toBeTruthy();
    const { files } = (await commit.json()) as { files: Record<string, string> };
    const committed = files['template.yaml'];
    expect(committed).toContain('model: proposed-model');
    expect(committed).toContain('description: UPSTREAM PR review');
    // The user edited the agent.model path, so their edit wins there (the
    // upstream model on that path is replaced); the models window on a
    // different path is untouched.
    expect(committed).not.toContain('model: upstream-model');
    expect(committed).toContain('model: litellm/test/fixture-reviewer');
  } finally {
    await restoreForgeFile(request, original);
  }
});

test('Force applies the whole proposed document over the moved source', async ({ page, request }) => {
  page.setExtraHTTPHeaders(FIXTURE_USER);
  await page.goto('/templates/pr-review');
  await islandReady(page, 'code-island', 15000);
  await page.waitForFunction(() => (window as unknown as { harmostesProposeBase?: { document?: string } }).harmostesProposeBase?.document);

  const original = await mutateForgeFile(request, (c) =>
    c
      .replace('description: PR review', 'description: UPSTREAM PR review')
      .replace('model: litellm/test/fixture-reviewer', 'model: upstream-model'),
  );

  try {
    await page.locator('input[name="agent.model"]').fill('proposed-model');
    await page.getByTestId('inspector-apply').click();
    await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');

    await page.getByTestId('propose-button').click();
    await expect(page.getByTestId('conflict-panel')).toBeVisible();
    await page.getByTestId('conflict-force').click();
    await expect(page.getByTestId('propose-status')).toContainText('merge request opened on branch harmostes-ui/pr-review-');

    // Force applies the whole proposed document: the upstream description
    // change is overwritten (the silent merge the user accepted).
    const commit = await request.get('/__fixture/forge/last-commit');
    const { files } = (await commit.json()) as { files: Record<string, string> };
    const committed = files['template.yaml'];
    expect(committed).toContain('model: proposed-model');
    expect(committed).not.toContain('UPSTREAM PR review');
  } finally {
    await restoreForgeFile(request, original);
  }
});
