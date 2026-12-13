// Template Canvas (ADR-0012 canvas amendment, #1077 slice 2): the template
// document as a dagre-laid @xyflow/react projection, toggled against the
// Workflow Code island. This tier proves what goquery cannot: the island
// actually mounts (state flips to ready), the projection reads the REAL
// document (the fixture pr-review template projects prepare → agent →
// deploy with the gate riding the agent card), the toggle swaps panes
// without losing either mount, and the canvas re-projects when the
// document changes (the inspector-apply seam — here driven directly
// through the island handle, the same call the inspector form makes).
import { test, expect } from '@playwright/test';
import { islandReady } from './helpers';

test('canvas projects the document as pipeline cards', async ({ page }) => {
  await page.goto('/templates/pr-review');
  await islandReady(page); // code island first — the canvas reads its document

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island');

  // The graph mounted: three pipeline cards from the fixture pr-review
  // template, chained prepare → agent → deploy (the gate is an agent-card
  // fact, never a separate node).
  const nodes = canvas.locator('.react-flow__node');
  await expect(nodes).toHaveCount(3);
  const ids = await nodes.evaluateAll((els) => els.map((e) => e.getAttribute('data-id')));
  expect(ids).toEqual(['prepare', 'agent', 'deploy']);
  await expect(canvas.locator('.react-flow__edge')).toHaveCount(2);

  // Identity on the cards (arc-4 language): the agent card names the model
  // and the gate; the deploy card names its plugin.
  const agentCard = canvas.locator('.react-flow__node[data-id="agent"] .cn-card');
  await expect(agentCard).toContainText('Agent');
  await expect(agentCard).toContainText('litellm/test/fixture-reviewer');
  await expect(agentCard).toContainText('gate');
  await expect(agentCard).toContainText('pr-review');
  const deployCard = canvas.locator('.react-flow__node[data-id="deploy"] .cn-card');
  await expect(deployCard).toContainText('plugin');
  await expect(deployCard).toContainText('noop');

  // The projection API agrees with the DOM — one function, one truth.
  const proj = await page.evaluate(() => window.harmostesCanvas.project());
  expect(proj.nodes.map((n) => n.id)).toEqual(['prepare', 'agent', 'deploy']);
});

test('canvas and code toggle swap panes, both mounts survive', async ({ page }) => {
  await page.goto('/templates/pr-review');
  const code = await islandReady(page);

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island');
  await expect(canvas).toBeVisible();
  await expect(code).toBeHidden();

  // Back to code: the same Monaco mount is shown (no re-init flicker —
  // the island element is never replaced), state still ready.
  await page.getByTestId('view-toggle-code').click();
  await expect(code).toBeVisible();
  await expect(canvas).toBeHidden();
  await expect(code).toHaveAttribute('data-island-state', 'ready');

  // Toggle state is honest: aria-pressed follows the active projection.
  await expect(page.getByTestId('view-toggle-code')).toHaveAttribute('aria-pressed', 'true');
  await expect(page.getByTestId('view-toggle-canvas')).toHaveAttribute('aria-pressed', 'false');
});

test('canvas re-projects when the document changes', async ({ page }) => {
  await page.goto('/templates/pr-review');
  await islandReady(page);

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island');
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);

  // Drop the deploy stage from the document — exactly what an inspector
  // apply does behind the scenes (island.setText → the glue's wrapped
  // handle re-projects). The canvas must lose the node without a remount.
  await page.evaluate(() => {
    const island = window.harmostesCodeIsland;
    const doc = window.HarmostesCanvasIsland.parseYAML(island.getText());
    delete doc.spec.deploy;
    island.setText(window.HarmostesCanvasIsland.stringifyYAML(doc));
  });
  await expect(canvas.locator('.react-flow__node')).toHaveCount(2);
  const ids = await canvas.locator('.react-flow__node').evaluateAll((els) => els.map((e) => e.getAttribute('data-id')));
  expect(ids).toEqual(['prepare', 'agent']);
});

test('a shapeless document renders the honest empty state', async ({ page }) => {
  await page.goto('/templates/pr-review');
  await islandReady(page);

  await page.getByTestId('view-toggle-canvas').click();
  await islandReady(page, 'canvas-island');

  await page.evaluate(() => {
    window.harmostesCodeIsland.setText(
      'apiVersion: harmostes.dev/v1alpha1\nkind: WorkflowTemplate\nspec:\n  description: bare\n',
    );
  });
  await expect(page.getByTestId('canvas-empty')).toBeVisible();
  await expect(page.getByTestId('canvas-empty')).toContainText('no pipeline shape');
});

test('card click focuses the node inspector (identity on card, config behind click)', async ({ page }) => {
  await page.goto('/templates/pr-review');
  await islandReady(page);

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island');
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);

  // The agent card navigates to the inspector's agent panel — the same
  // ?node= path the topology SVG links use; the inspector form re-renders
  // server-side for the selected node.
  await canvas.locator('.react-flow__node[data-id="agent"] .cn-card').click();
  await page.waitForURL(/node=agent/);
  const form = page.getByTestId('inspector-form');
  await expect(form).toHaveAttribute('data-node', 'agent');

  // The deploy card targets its own panel: back on the canvas (the page
  // reloaded for node=agent — the toggle remounts it), one click through.
  await page.getByTestId('view-toggle-canvas').click();
  await islandReady(page, 'canvas-island');
  await page.locator('.react-flow__node[data-id="deploy"] .cn-card').click();
  await page.waitForURL(/node=deploy/);
  await expect(page.getByTestId('inspector-form')).toHaveAttribute('data-node', 'deploy');
});

// Schema diagnostics chip (slice 4): the canvas re-reads the code island's
// markers() and shows the verdict as a chip — the same truth, a second
// surface. markers() lags setText (Monaco validates async), so appearance
// AND disappearance are polled.
test('schema violations surface as a diagnostics chip on the canvas', async ({ page }) => {
  await page.goto('/templates/pr-review');
  await islandReady(page);

  await page.getByTestId('view-toggle-canvas').click();
  const canvas = await islandReady(page, 'canvas-island');
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);

  // The fixture document is valid — no chip ships on a clean projection.
  await expect(page.getByTestId('canvas-diagnostics')).toHaveCount(0);

  // Break the document the way the code-island spec does; the chip is
  // polled into existence by the glue's marker re-reads.
  await page.evaluate(() => window.harmostesCodeIsland.setText('spec: 42\n'));
  await expect(page.getByTestId('canvas-diagnostics')).toBeVisible({ timeout: 10000 });
  const chip = page.getByTestId('canvas-diagnostics');
  await expect(chip).toContainText('schema:');
  await expect(chip).toContainText('issue');
  // Chip + honest empty state coexist: spec 42 projects no cards.
  await expect(page.getByTestId('canvas-empty')).toBeVisible();

  // Restore the known-valid document (code-island.spec.ts's) — the chip
  // clears with the markers; the verdict is live, not a one-shot lint.
  await page.evaluate(() =>
    window.harmostesCodeIsland.setText(
      'apiVersion: harmostes.dev/v1alpha1\nkind: WorkflowTemplate\nspec:\n  description: ok\n  prepare:\n    plugin:\n      name: workspace\n  agent:\n    model: any\n  deploy:\n    plugin:\n      name: post-review\n',
    ),
  );
  await expect(page.getByTestId('canvas-diagnostics')).toHaveCount(0, { timeout: 10000 });
  await expect(canvas.locator('.react-flow__node')).toHaveCount(3);
});

// Propose save gate (slice 4): with schema markers up, the propose button
// refuses client-side — the server compiles the spec itself
// (graph.CompileTemplate), so an invalid document is only a wasted
// round-trip. The button stays enabled; no navigation, no fetch.
test('propose refuses a schema-invalid document without a round-trip', async ({ page }) => {
  page.setExtraHTTPHeaders({ 'X-Harmostes-Dev-User': 'fixture-user' });
  await page.goto('/templates/pr-review');
  await islandReady(page);

  await page.evaluate(() => window.harmostesCodeIsland.setText('spec: 42\n'));
  await expect
    .poll(() => page.evaluate(() => window.harmostesCodeIsland.markers().length), { timeout: 10000 })
    .toBeGreaterThan(0);
  const count = await page.evaluate(() => window.harmostesCodeIsland.markers().length);

  let proposals = 0;
  await page.route('**/templates/pr-review/propose', async (route) => {
    proposals++;
    await route.fulfill({
      status: 200,
      contentType: 'application/json',
      body: JSON.stringify({ url: 'https://git.example/mr/1', branch: 'harmostes-ui/x' }),
    });
  });

  await page.getByTestId('propose-button').click();
  await expect(page.getByTestId('propose-status')).toContainText('schema invalid');
  await expect(page.getByTestId('propose-status')).toContainText(String(count));
  expect(proposals).toBe(0); // refused BEFORE the fetch — the bridge never saw it
  expect(new URL(page.url()).pathname).toBe('/templates/pr-review'); // no navigation
  await expect(page.getByTestId('propose-button')).toBeEnabled();
});
