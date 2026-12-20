// New-template authoring page (#1087 slice 5b; editing arc #1112): the
// browser-behavior tier for /templates/new. The goquery component tier pins
// the DOM contract; this tier proves the GLUE: typing mutates the island
// document (the single truth), palette controls re-project the canvas, the
// agent toggle adds and removes the agent node, canvas card clicks focus the
// inspector IN PAGE (no navigation — that would destroy the unsaved
// document), Save creates the cluster-native WorkflowTemplate CR and lands
// on its detail page (Save / Test / Export), and the test loop
// creates/arms/triggers a REAL throwaway CR in the fixture world (then
// cleans it up — 5b ships no auto-delete). The retired propose-new shortcut
// never renders.
//
// Tests that need a KNOWN document set it through the island handle (the
// same call an inspector apply makes), so they do not depend on the
// skeleton's exact stage contents.
import { test, expect } from '@playwright/test';
import { islandReady } from './helpers';

const WRITER_HEADERS = { 'X-Harmostes-Dev-User': 'fixture-user' };

const CANONICAL_DOC =
  'apiVersion: harmostes.dev/v1alpha1\nkind: WorkflowTemplate\nmetadata:\n  name: e2e-template\nspec:\n  description: e2e\n  prepare:\n    plugin:\n      name: workspace\n  agent:\n    model: litellm/test/fixture-reviewer\n    gate:\n      plugin:\n        name: pr-review\n  deploy:\n    plugin:\n      name: noop\n';

async function gotoNew(page) {
  await page.setExtraHTTPHeaders(WRITER_HEADERS);
  await page.goto('/templates/new');
  await islandReady(page); // code island first — everything reads its document
}

async function docOf(page) {
  return page.evaluate(() => window.HarmostesCanvasIsland.parseYAML(window.harmostesCodeIsland.getText()));
}

test('renders an editable skeleton authoring page', async ({ page }) => {
  await gotoNew(page);

  // EDITABLE: no data-readonly on the code island (the detail page sets it).
  const island = page.getByTestId('code-island');
  await expect(island).not.toHaveAttribute('data-readonly', /.*/);

  // The skeleton is a real template document.
  const doc = await docOf(page);
  expect(doc.kind).toBe('WorkflowTemplate');

  // The library CTA links here.
  await page.goto('/templates');
  const cta = page.getByTestId('tpl-new-template');
  await expect(cta).toBeVisible();
  expect(await cta.getAttribute('href')).toBe('/templates/new');
});

test('typing a name mutates the document metadata.name, invalid names are refused', async ({ page }) => {
  await gotoNew(page);

  await page.getByTestId('new-name').fill('e2e-review');
  const named = await docOf(page);
  expect(named.metadata.name).toBe('e2e-review');

  // A DNS-invalid name clears metadata.name and says so — a broken name
  // can never ride a propose or a test run.
  await page.getByTestId('new-name').fill('Bad_Name!');
  await expect(page.getByTestId('new-name-status')).toContainText('invalid template name');
  const broken = await docOf(page);
  expect(broken.metadata.name).toBe('');

  await page.getByTestId('new-name').fill('e2e-review');
  await expect(page.getByTestId('new-name-status')).toHaveText('');
});

test('the description input syncs spec.description', async ({ page }) => {
  await gotoNew(page);
  await page.getByTestId('new-description').fill('reviews PRs politely');
  const doc = await docOf(page);
  expect(doc.spec.description).toBe('reviews PRs politely');
});

test('palette plugin changes re-project the canvas; agent toggle adds/removes the node', async ({ page }) => {
  await gotoNew(page);

  // A KNOWN document first — the assertions below must not depend on the
  // skeleton's exact stage contents.
  await page.evaluate((text) => window.harmostesCodeIsland.setText(text), CANONICAL_DOC);

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island-new');
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);

  // Palette mutation — the picker is a <select> when the server embedded a
  // plugin vocabulary (live templates are the vocabulary) and a free-text
  // <input> when it didn't (honest degradation). Either way the VALUE
  // CHANGE is what re-projects the prepare card; the specific name is
  // whatever the environment offers.
  const preparePicker = page.getByTestId('palette-prepare-plugin');
  const newPlugin = await preparePicker.evaluate((el) => {
    if (el.tagName === 'SELECT') {
      const opt = Array.from(el.options).find((o) => o.value && o.value !== el.value);
      return opt ? opt.value : null;
    }
    return el.value === 'git-clone' ? 'workspace' : 'git-clone';
  });
  expect(newPlugin, 'the palette must offer at least one plugin to switch to').toBeTruthy();
  if (await preparePicker.evaluate((el) => el.tagName === 'SELECT')) {
    await preparePicker.selectOption(newPlugin);
  } else {
    await preparePicker.fill(newPlugin);
    await preparePicker.blur();
  }
  await expect(canvas.locator('.react-flow__node[data-id="prepare"] .cn-card')).toContainText(newPlugin);

  // Toggle OFF: the agent node (and its gate) leaves the document.
  await page.getByTestId('agent-toggle').uncheck();
  await expect(canvas.locator('.react-flow__node')).toHaveCount(2);
  const shrunk = await docOf(page);
  expect(shrunk.spec.agent).toBeUndefined();

  // Toggle ON: the remembered spec is restored verbatim.
  await page.getByTestId('agent-toggle').check();
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);
  const grown = await docOf(page);
  expect(grown.spec.agent.model).toBe('litellm/test/fixture-reviewer');
  expect(grown.spec.agent.gate.plugin.name).toBe('pr-review');
});

test('canvas card click focuses the inspector IN PAGE (no navigation)', async ({ page }) => {
  await gotoNew(page);
  await page.evaluate((text) => window.harmostesCodeIsland.setText(text), CANONICAL_DOC);

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island-new');
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);

  await canvas.locator('.react-flow__node[data-id="agent"] .cn-card').click();

  // No navigation: same URL, inspector focused and populated from the doc.
  expect(new URL(page.url()).pathname).toBe('/templates/new');
  const form = page.getByTestId('inspector-new-form');
  await expect(form).toBeVisible();
  await expect(form).toHaveAttribute('data-node', 'agent');
  await expect(page.getByTestId('inspector-new-empty')).toBeHidden();
  await expect(page.getByTestId('inspector-new-node')).toHaveText('agent');
  const model = form.locator('[name="agent.model"]');
  await expect(model).toHaveValue('litellm/test/fixture-reviewer');

  // Apply = the stateless inspect transform, then the island re-truths.
  await model.fill('litellm/test/e2e-model');
  await page.getByTestId('inspector-apply').click();
  await expect(page.getByTestId('inspector-status')).toContainText('applied 1 change');
  const doc = await docOf(page);
  expect(doc.spec.agent.model).toBe('litellm/test/e2e-model');

  // The palette picker re-synced off the document too.
  await expect(page.getByTestId('palette-agent-plugin')).toHaveValue('pr-review');
});

test('save gate: name required, 409 shown honestly, success redirects to the template page', async ({ page }) => {
  await gotoNew(page);

  // The retired propose-new shortcut is gone: Save (cluster-native create)
  // is the page's save path; Export lives on the saved template's page.
  await expect(page.getByTestId('propose-new-button')).toHaveCount(0);
  await expect(page.getByTestId('create-panel')).toBeVisible();

  let saves = 0;
  await page.route('**/templates/new', async (route) => {
    if (route.request().method() !== 'POST') {
      await route.continue();
      return;
    }
    saves++;
    if (saves === 1) {
      await route.fulfill({ status: 409, contentType: 'text/plain; charset=utf-8', body: 'A template named "e2e-review" already exists — open its page to edit it' });
      return;
    }
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ name: 'e2e-review', redirect: '/templates' }),
    });
  });

  // Gate 1: unnamed documents are refused client-side — no round-trip.
  await page.getByTestId('create-button').click();
  await expect(page.getByTestId('create-status')).toContainText('valid template name is required');
  expect(saves).toBe(0);

  await page.getByTestId('new-name').fill('e2e-review');

  // 409: the server's refusal surfaces verbatim, the button stays live.
  await page.getByTestId('create-button').click();
  await expect(page.getByTestId('create-status')).toContainText('rejected (409)');
  await expect(page.getByTestId('create-status')).toContainText('already exists');

  // Success: the glue follows the redirect the route answers.
  await page.getByTestId('create-button').click();
  await expect(page).toHaveURL(/\/templates$/);
  expect(saves).toBe(2);
});

test('create → detail → test loop → export lands a branch/PR payload', async ({ page }) => {
  await gotoNew(page);

  // Unique per run — the fixture world is shared and the create is REAL.
  const stamp = Date.now();
  const name = `e2e-created-${stamp}`;
  await page.getByTestId('new-name').fill(name);
  await page.getByTestId('create-button').click();

  // Save = cluster-native CR create → redirect to the template's detail page.
  await expect(page).toHaveURL(new RegExp(`/templates/${name}$`));
  await islandReady(page, 'code-island', 15000);

  // The cluster-native affordance split: Save / Test / Export, no propose.
  await expect(page.getByTestId('provenance-chip')).toHaveText('ui-authored');
  await expect(page.getByTestId('save-panel')).toBeVisible();
  await expect(page.getByTestId('test-panel')).toBeVisible();
  await expect(page.getByTestId('export-panel')).toBeVisible();
  await expect(page.getByTestId('export-source')).toContainText('github:golden-owner/golden-repo');
  await expect(page.getByTestId('propose-panel')).toHaveCount(0);

  // Test loop on the saved template: creates test-<name> (real throwaway CR
  // in the fixture world), arms it, triggers once and links the workflow.
  await page.getByTestId('test-run').click();
  await expect(page.getByTestId('test-status')).toContainText('triggered', { timeout: 15000 });
  const wfName = `test-${name}`.slice(0, 63);
  const testLink = page.getByTestId('test-link');
  await expect(testLink).toBeVisible();
  expect(await testLink.getAttribute('href')).toBe(`/workflows/${wfName}`);
  const wfDetail = await page.request.get(`/workflows/${wfName}`, { headers: WRITER_HEADERS });
  expect(wfDetail.status()).toBe(200);

  // Export: the fixture source names a fictional repo, so the tier
  // intercepts the route and pins the glue's call + MR link; the forge
  // payload itself is pinned by the component tier's fake forge.
  let exportMethod = '';
  await page.route(`**/templates/${name}/export`, async (route) => {
    exportMethod = route.request().method();
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ url: 'https://git.example/mr/77', branch: `harmostes-ui/export-${name}-77` }),
    });
  });
  await page.getByTestId('export-button').click();
  await expect(page.getByTestId('export-status')).toContainText('merge request opened on branch harmostes-ui/export-');
  await expect(page.getByTestId('export-link')).toHaveAttribute('href', 'https://git.example/mr/77');
  expect(exportMethod).toBe('POST');

  // Cleanup the throwaway workflow (5b ships no auto-delete; the template
  // CR stays — the fixture world has no template delete route).
  const del = await page.request.post(`/workflows/${wfName}/delete`, { headers: WRITER_HEADERS });
  expect(del.status()).toBeLessThan(400);
});

test('test loop creates, arms and triggers a real throwaway CR in the fixture world', async ({ page }) => {
  await gotoNew(page);

  // Unique per run; the loop always prefixes test- for throwaway clarity.
  const stamp = Date.now();
  await page.getByTestId('new-name').fill(`e2e-loop-${stamp}`);
  await page.getByTestId('test-run').click();

  const status = page.getByTestId('test-status');
  // The loop is create→enable→trigger in one click; on the in-process
  // fixture the intermediate stages can pass before this assertion polls
  // (CI caught exactly that race — "created (paused)" vs "armed" vs
  // "triggered"). The FINAL state is the load-bearing outcome; the stages
  // are display polish asserted implicitly by reaching it.
  await expect(status).toContainText('triggered', { timeout: 15000 });

  const wfName = `test-e2e-loop-${stamp}`;
  const link = page.getByTestId('test-link');
  await expect(link).toBeVisible();
  expect(await link.getAttribute('href')).toBe(`/workflows/${wfName}`);

  // The CR exists and its detail page renders (the run is live there).
  const detail = await page.request.get(`/workflows/${wfName}`, { headers: WRITER_HEADERS });
  expect(detail.status()).toBe(200);

  // Cleanup — 5b ships NO auto-delete; removal is one POST on the detail
  // page (the lifecycle verb), which is exactly what the test does.
  const del = await page.request.post(`/workflows/${wfName}/delete`, { headers: WRITER_HEADERS });
  expect(del.status()).toBeLessThan(400);
  // The detail route renders missing CRs as the error page (handlers.go's
  // renderError = 200 + error.html — status-coded refusals are the write
  // path's rule, not reads'), so the deletion proof is the page text.
  const gone = await page.request.get(`/workflows/${wfName}`, { headers: WRITER_HEADERS });
  expect(await gone.text()).toContain('Workflow not found: ' + wfName);
});
