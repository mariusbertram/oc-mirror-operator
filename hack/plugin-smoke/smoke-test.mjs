// Validate actual federation against origin-console, not a standalone dev server.
// Seed via seed.mjs before running. Screenshots and a JSON report survive failures.
import { chromium } from 'playwright';
import assert from 'node:assert/strict';
import { mkdir, readFile, writeFile } from 'node:fs/promises';
import path from 'node:path';
import { execFileSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';

const BASE_URL = process.env.CONSOLE_URL || 'http://localhost:9000';
const ARTIFACT_ROOT = process.env.SMOKE_ARTIFACT_DIR || 'artifacts';
let ARTIFACTS;
let themeEvidence;
const PLUGIN_SIGNAL = /oc-mirror-operator|exposed-\w+Page|React error/i;
const PREFIX = '/oc-mirror/targets/demo-target';
const IMAGESET = `${PREFIX}/imagesets/demo-imageset`;
const CONTENT = `${PREFIX}/namespaces/oc-mirror-demo/imagesets/demo-imageset`;
const visible = (locator) => locator.waitFor({ state: 'visible', timeout: 30_000 });
const text = async (page, value) => visible(page.getByText(value, { exact: false }).first());
const button = (page, name) => page.getByRole('button', { name, exact: true });

function kubectl(args, options = {}) {
  const context = process.env.SMOKE_KUBE_CONTEXT;
  const prefix = context ? ['--context', context] : [];
  return execFileSync('kubectl', [...prefix, ...args], { stdio: 'inherit', ...options });
}

function reseed() {
  const fixture = (extra = []) => execFileSync(process.execPath,
    [fileURLToPath(new URL('./seed.mjs', import.meta.url)), ...extra]);
  // Clean up any smoke-created exports from a prior theme pass or failed run.
  kubectl(['delete', 'mirrorexport', 'smoke-created-export', '-n', 'oc-mirror-demo', '--ignore-not-found=true', '--wait=true']);
  // Clean up resources created by create-dialog smoke checks so each theme starts fresh.
  kubectl(['delete', 'mirrortarget', 'smoke-target', '-n', 'oc-mirror-demo', '--ignore-not-found=true', '--wait=true']);
  kubectl(['delete', 'imageset', 'smoke-imageset', '-n', 'oc-mirror-demo', '--ignore-not-found=true', '--wait=true']);
  // Resync writes compressed image-state keys; apply alone leaves those keys
  // and annotations behind, making the next theme's fixture inconsistent.
  kubectl(['delete', '-f', '-', '--ignore-not-found=true', '--wait=true'],
    { input: fixture(), stdio: ['pipe', 'inherit', 'inherit'] });
  kubectl(['apply', '-f', '-'], { input: fixture(), stdio: ['pipe', 'inherit', 'inherit'] });
  kubectl(['patch', 'mirrortarget', 'demo-target', '-n', 'oc-mirror-demo',
    '--subresource=status', '--type=merge', '-p', fixture(['--status']).toString().trim()]);
  kubectl(['patch', 'mirrorexport', 'demo-export', '-n', 'oc-mirror-demo',
    '--subresource=status', '--type=merge', '-p', fixture(['--export-status']).toString().trim()]);
}

function bumpTargetStatus(targetName) {
  const readMeta = () => kubectl(['get', 'mirrortarget', targetName, '-n', 'oc-mirror-demo',
    '-o', 'jsonpath={.metadata.resourceVersion} {.metadata.generation}'],
  { stdio: ['ignore', 'pipe', 'inherit'] }).toString().trim().split(/\s+/);
  const [beforeRV, beforeGen] = readMeta();
  kubectl(['patch', 'mirrortarget', targetName, '-n', 'oc-mirror-demo',
    '--subresource=status', '--type=merge', '-p', '{"status":{"mirroredImages":31}}']);
  const [afterRV, afterGen] = readMeta();
  assert.notEqual(afterRV, beforeRV, `Status patch did not bump resourceVersion for ${targetName}`);
  assert.equal(afterGen, beforeGen, `Status patch unexpectedly changed generation for ${targetName}`);
}

async function themeState(page, theme) {
  const state = await page.evaluate(() => {
    const root = document.documentElement;
    const style = getComputedStyle(root);
    const pf6 = style.getPropertyValue('--pf-t--global--background--color--primary--default').trim();
    const background = pf6 || style.getPropertyValue('--pf-v5-global--BackgroundColor--100').trim();
    const canvas = document.createElement('canvas');
    const ctx = canvas.getContext('2d');
    ctx.fillStyle = background.replace(/rgba\(([^,]+),([^,]+),([^,]+),[^)]+\)/, 'rgb($1,$2,$3)');
    ctx.fillRect(0, 0, 1, 1);
    return {
      classes: root.className, osDark: matchMedia('(prefers-color-scheme: dark)').matches,
      preference: JSON.parse(localStorage.getItem('console-user-settings') || '{}')['console.theme'],
      background, backgroundRGB: [...ctx.getImageData(0, 0, 1, 1).data].slice(0, 3),
      foreground: style.getPropertyValue(pf6 ? '--pf-t--global--text--color--regular' : '--pf-v5-global--Color--100').trim(),
      patternFly: pf6 ? 6 : 5,
    };
  });
  assert.equal(state.preference, theme, 'Console did not persist its authoritative console.theme preference');
  assert.equal(/(?:pf-v[56]-theme-dark|pf-theme-dark)/.test(state.classes), theme === 'dark',
    'Console theme classes disagree with the chosen preference');
  assert.equal(state.osDark, theme !== 'dark', 'The OS must disagree with the explicit Console theme');
  const expectedBackground = theme === 'light' ? [255, 255, 255]
    : state.patternFly === 6
      ? process.env.CONSOLE_VERSION === '5.0' ? [42, 42, 42] : [41, 41, 41]
      : [27, 29, 33];
  assert.deepEqual(state.backgroundRGB, expectedBackground,
    `Unexpected ${theme} PF${state.patternFly} primary background: ${state.background}`);
  return state;
}

async function chooseTheme(context, theme) {
  const page = await context.newPage();
  await page.addLocatorHandler(button(page, 'Skip tour'), async () => button(page, 'Skip tour').click());
  const diagnostics = [];
  page.on('pageerror', (err) => diagnostics.push(`[pageerror] ${err.message}`));
  page.on('console', (msg) => {
    if (msg.type() === 'error') diagnostics.push(`[console.error] ${msg.text().slice(0, 500)}`);
  });
  page.on('response', (resp) => {
    if (resp.status() >= 400) diagnostics.push(`[response ${resp.status()}] ${resp.url()}`);
  });
  try {
    await page.goto(`${BASE_URL}/user-preferences/general`, { waitUntil: 'domcontentloaded' });
    const field = page.locator('[data-test="console.theme field"]');
    await visible(field.or(button(page, 'Skip tour')).first());
  } catch (err) {
    const url = page.url();
    const body = await page.locator('body').innerText().catch(() => '<unreadable>');
    await page.screenshot({ path: path.join(ARTIFACTS, 'user-preferences-failure.png'), fullPage: true }).catch(() => {});
    diagnostics.push(`[url] ${url}`);
    diagnostics.push(`[body] ${body.slice(0, 500)}`);
    for (const d of diagnostics) console.error(d);
    throw err;
  }
  const field = page.locator('[data-test="console.theme field"]');
  await visible(field);
  await field.getByRole('button').click();
  await page.getByRole('option', { name: theme === 'dark' ? 'Dark' : 'Light', exact: true }).click();
  await page.waitForFunction((selected) =>
    JSON.parse(localStorage.getItem('console-user-settings') || '{}')['console.theme'] === selected, theme);
  await page.reload({ waitUntil: 'domcontentloaded' });
  await visible(field);
  const state = await themeState(page, theme);
  await page.screenshot({ path: path.join(ARTIFACTS, 'console-preference.png'), fullPage: true });
  await page.close();
  return state;
}

async function contrastEvidence(page, scope, label) {
  const count = await scope.count();
  if (count > 1) {
    for (let i = 0; i < count; i++) await contrastEvidence(page, scope.nth(i), `${label} section ${i + 1}`);
    return;
  }
  await page.waitForTimeout(250); // Measure settled PF hover/disabled/tab color transitions.
  const evidence = await scope.evaluate(async (root) => {
    const rgba = (value) => {
      const canvas = document.createElement('canvas');
      const ctx = canvas.getContext('2d');
      ctx.fillStyle = value;
      ctx.fillRect(0, 0, 1, 1);
      return [...ctx.getImageData(0, 0, 1, 1).data].map((v, i) => i === 3 ? v / 255 : v);
    };
    const mix = (front, back) => [...front.slice(0, 3).map((v, i) => v * front[3] + back[i] * (1 - front[3])), 1];
    const html = document.documentElement;
    const htmlStyle = getComputedStyle(html);
    let backdrop;
    // The 4.22 Console uses translucent glass surfaces over a real SVG image.
    // Ignoring that image incorrectly composites dark surfaces over white.
    if (htmlStyle.backgroundImage !== 'none') {
      const url = htmlStyle.backgroundImage.match(/^url\(["']?(.+?)["']?\)$/)?.[1];
      if (!url) throw new Error(`Unsupported Console background: ${htmlStyle.backgroundImage}`);
      const image = new Image();
      image.src = url;
      await image.decode();
      const canvas = document.createElement('canvas');
      canvas.width = html.clientWidth;
      canvas.height = htmlStyle.backgroundAttachment === 'fixed' ? innerHeight : html.scrollHeight;
      const ctx = canvas.getContext('2d');
      let width = image.naturalWidth, height = image.naturalHeight;
      if (['cover', 'contain'].includes(htmlStyle.backgroundSize)) {
        const scale = Math[htmlStyle.backgroundSize === 'cover' ? 'max' : 'min'](canvas.width / width, canvas.height / height);
        width *= scale;
        height *= scale;
      } else if (htmlStyle.backgroundSize !== 'auto') {
        throw new Error(`Unsupported Console background size: ${htmlStyle.backgroundSize}`);
      }
      const positions = htmlStyle.backgroundPosition.split(' ');
      if (!positions.every((v) => v.endsWith('%') || v === '0px')) {
        throw new Error(`Unsupported Console background position: ${htmlStyle.backgroundPosition}`);
      }
      const x = (canvas.width - width) * parseFloat(positions[0]) / 100;
      const y = (canvas.height - height) * parseFloat(positions[1] || positions[0]) / 100;
      ctx.drawImage(image, x, y, width, height);
      backdrop = (element) => {
        const rect = element.getBoundingClientRect();
        const px = Math.max(0, Math.min(canvas.width - 1, Math.floor(rect.x + rect.width / 2)));
        const py = Math.max(0, Math.min(canvas.height - 1, Math.floor(rect.y + rect.height / 2
          + (htmlStyle.backgroundAttachment === 'fixed' ? 0 : scrollY))));
        const pixel = [...ctx.getImageData(px, py, 1, 1).data].map((v, i) => i === 3 ? v / 255 : v);
        return mix(pixel, [255, 255, 255, 1]);
      };
    }
    const background = (element) => {
      const chain = [];
      for (let el = element; el; el = el.parentElement) chain.unshift(el);
      return chain.reduce((bg, el) => {
        let result = mix(rgba(getComputedStyle(el).backgroundColor), bg);
        // PF6 labels paint their colored pill on ::before, behind their text.
        if (el.matches('.pf-v6-c-label__content')) {
          result = mix(rgba(getComputedStyle(el, '::before').backgroundColor), result);
        }
        return result;
      }, backdrop ? backdrop(element) : [255, 255, 255, 1]);
    };
    const luminance = (rgb) => rgb.slice(0, 3).map((v) => {
      const c = v / 255;
      return c <= 0.04045 ? c / 12.92 : ((c + 0.055) / 1.055) ** 2.4;
    }).reduce((sum, v, i) => sum + v * [0.2126, 0.7152, 0.0722][i], 0);
    const ratio = (a, b) => {
      const first = luminance(a), second = luminance(b);
      return (Math.max(first, second) + 0.05) / (Math.min(first, second) + 0.05);
    };
    const samples = [];
    for (const el of root.querySelectorAll('*')) {
      if (!(el instanceof HTMLElement) || !el.checkVisibility() || el.closest('[disabled], [aria-disabled="true"]')) continue;
      const directText = [...el.childNodes].filter((n) => n.nodeType === Node.TEXT_NODE).map((n) => n.textContent).join('').trim();
      if (!directText || ['OPTION', 'SCRIPT', 'STYLE'].includes(el.tagName)) continue;
      const style = getComputedStyle(el), bg = background(el);
      const large = parseFloat(style.fontSize) >= 24 || (parseFloat(style.fontSize) >= 18.66 && parseFloat(style.fontWeight) >= 700);
      samples.push({
        text: directText.slice(0, 100), tag: el.tagName, className: el.className,
        foreground: style.color, background: bg.slice(0, 3), border: style.borderColor,
        ratio: ratio(mix(rgba(style.color), bg), bg), minimum: large ? 3 : 4.5,
      });
    }
    const selects = [...root.querySelectorAll('select')].map((el) => {
      const style = getComputedStyle(el);
      return { className: el.className, color: style.color, background: style.backgroundColor, border: style.borderColor,
        ratio: ratio(mix(rgba(style.color), background(el)), background(el)),
        backgroundMatchesToken: rgba(style.backgroundColor).every((v, i) =>
          v === rgba(style.getPropertyValue('--pf-v6-global--BackgroundColor--100'))[i]),
        foregroundMatchesToken: rgba(style.color).every((v, i) =>
          v === rgba(style.getPropertyValue('--pf-v6-global--Color--100'))[i]),
        borderMatchesToken: rgba(style.borderTopColor).every((v, i) =>
          v === rgba(style.getPropertyValue('--pf-v6-global--BorderColor--100'))[i]),
        colorScheme: style.colorScheme, options: [...el.options].map((option) => {
          const s = getComputedStyle(option);
          return { text: option.text, color: s.color, background: s.backgroundColor };
        }) };
    });
    const style = getComputedStyle(root);
    const token = (name) => style.getPropertyValue(name).trim();
    const tokens = {
      background: token('--pf-v6-global--BackgroundColor--100'),
      foreground: token('--pf-v6-global--Color--100'),
      border: token('--pf-v6-global--BorderColor--100'),
    };
    const panes = [...root.querySelectorAll('.mirror-dual-pane')].map((el) => {
      const s = getComputedStyle(el);
      return { background: s.backgroundColor, border: s.borderTopColor,
        backgroundMatchesToken: rgba(s.backgroundColor).every((v, i) => v === rgba(tokens.background)[i]),
        borderMatchesToken: rgba(s.borderTopColor).every((v, i) => v === rgba(tokens.border)[i]),
        decorativeBorderContrast: ratio(rgba(s.borderTopColor), background(el)) };
    });
    const selectedRows = [...root.querySelectorAll('.mirror-dual-row--selected')].map((el) => {
      const shadow = getComputedStyle(el).boxShadow;
      const accent = shadow.match(/rgba?\([^)]+\)/)?.[0];
      return { shadow, accentContrast: accent ? ratio(rgba(accent), background(el)) : 0 };
    });
    return { samples, selects, panes, selectedRows, tokens, background: style.backgroundColor, consoleBackdrop: htmlStyle.backgroundImage };
  });
  themeEvidence.push({ path: new URL(page.url()).pathname, label, ...evidence });
  assert(evidence.samples.length, `${label}: no rendered text measured`);
  const failures = evidence.samples.filter((s) => s.ratio + 0.01 < s.minimum);
  assert.equal(failures.length, 0, `${label}: insufficient text contrast: ${JSON.stringify(failures)}`);
  for (const select of evidence.selects) {
    assert(select.ratio >= 4.5, 'Native select text must have sufficient contrast');
    if (select.className.includes('mirror-native-select')) {
      assert.equal(select.colorScheme, path.basename(ARTIFACTS), 'Native compact select must use the chosen Console color scheme');
      assert(select.backgroundMatchesToken && select.foregroundMatchesToken && select.borderMatchesToken,
        'Native compact select must resolve the real theme background/text/border tokens');
      for (const option of select.options) {
        assert.equal(option.color, select.color, 'Native option text must match its themed select');
        assert.equal(option.background, select.background, 'Native option background must match its themed select');
      }
    }
  }
  for (const pane of evidence.panes) {
    assert(pane.backgroundMatchesToken, 'Catalog/release pane background must resolve to the real theme token');
    assert(pane.borderMatchesToken, 'Catalog/release pane border must resolve to the real theme token');
  }
  for (const row of evidence.selectedRows) {
    assert(row.accentContrast >= 3, 'The meaningful selected-row control indicator needs at least 3:1 contrast');
  }
}

// Wait until a control is enabled and no CSS transition is running anymore.
async function settled(page, control) {
  await page.waitForFunction((element) => !element.disabled
    && !document.getAnimations().some((a) => a instanceof CSSTransition && a.playState === 'running'),
  await control.elementHandle());
}

async function toolbarSpacing(page) {
  const section = page.locator('.mirror-filter-toolbar > [class*="toolbar__content-section"]');
  await visible(section);
  const spacing = await section.evaluate((element) => {
    const styles = getComputedStyle(element);
    return { column: parseFloat(styles.columnGap), row: parseFloat(styles.rowGap), wrap: styles.flexWrap };
  });
  assert(spacing.column >= 16, 'Filter toolbar needs at least 16px horizontal spacing');
  assert(spacing.row >= 8, 'Wrapped filter toolbar needs at least 8px vertical spacing');
  assert.equal(spacing.wrap, 'wrap', 'Filter toolbar must allow responsive wrapping');
  const items = section.locator(':scope > [class*="toolbar__item"]');
  const first = await items.nth(0).boundingBox();
  const next = await items.nth(1).boundingBox();
  assert(first && next, 'Filter toolbar controls must be visible');
  if (next.y < first.y + first.height && first.y < next.y + next.height) {
    assert(next.x - first.x - first.width >= 15.5, 'Adjacent filter toolbar controls are too close');
  } else {
    assert(next.y - first.y - first.height >= 7.5, 'Wrapped filter toolbar controls are too close');
  }
}

async function tabs(page, names) {
  for (const [name, content] of names) {
    const tab = page.getByRole('tab', { name });
    await tab.click();
    assert.equal(await tab.getAttribute('aria-selected'), 'true', `Tab ${name} did not activate`);
    await text(page, content);
    await contrastEvidence(page, page.locator('.mirror-ui'), `tab ${content}`);
    await page.screenshot({
      path: path.join(ARTIFACTS, `tab-${new URL(page.url()).pathname.replace(/\W+/g, '_')}-${content.replace(/\W+/g, '_')}.png`),
      fullPage: true,
    });
  }
}

async function dialog(page, { opener, title, body, action, row, confirm = false }) {
  const scope = row ? page.getByRole('row').filter({ hasText: row }) : page;
  await button(scope, opener).click();
  const modal = page.getByRole('dialog', { name: title, exact: true });
  await visible(modal);
  await visible(modal.getByRole('heading', { name: title, exact: true }));
  await visible(modal.getByText(body, { exact: false }));
  // Check the visible footer (not merely a title or detached DOM node).
  const footer = modal.locator('[class*="modal-box__footer"]');
  await visible(footer);
  await visible(button(footer, action));
  await visible(button(footer, 'Cancel'));
  await contrastEvidence(page, modal, `dialog ${title}`);
  await page.screenshot({ path: path.join(ARTIFACTS, `dialog-${title.replace(/\W+/g, '_')}.png`), fullPage: true });
  await button(footer, 'Cancel').click();
  await modal.waitFor({ state: 'hidden' });
  if (confirm) {
    await button(scope, opener).click();
    const detaching = action === 'Detach ImageSet';
    const response = page.waitForResponse((r) => r.request().method() === 'PATCH'
      && r.url().endsWith(detaching ? '/demo-imageset/detach' : '/force-resync'));
    await button(modal, action).click();
    assert.equal((await response).status(), 204, `${action} API action failed`);
    await modal.waitFor({ state: 'hidden' });
    await text(page, detaching ? 'The ImageSet was not deleted.' : 'Force resync requested.');
  }
}

const PAGES = [
  { path: '/oc-mirror/targets', title: 'Mirror Targets', body: 'demo-target', toolbar: true },
  {
    path: '/oc-mirror/imagesets', title: 'ImageSets', body: 'demo-imageset', toolbar: true,
    interact: async (page) => {
      const row = (name) => page.getByRole('row').filter({ hasText: name });
      await visible(row('unbound-imageset').getByText('Unbound', { exact: true }));
      await visible(row('pending-imageset').getByText('Awaiting reconciliation'));
      await page.getByRole('combobox', { name: 'Filter by Mirror Target' }).selectOption({ label: 'Unbound' });
      await visible(row('unbound-imageset'));
      await row('demo-imageset').waitFor({ state: 'hidden' });
    },
  },
  { path: '/oc-mirror/failed', title: 'Pending & Failed Images', body: 'Smoke fixture registry unavailable', toolbar: true },
  {
    path: '/oc-mirror/exports', title: 'Mirror Exports', body: 'demo-export', toolbar: true,
    interact: async (page) => {
      // Create a MirrorExport and exercise release channel name + package channels typing (findings 3 & 4).
      await button(page, 'Create MirrorExport').click();
      await visible(page.getByLabel('MirrorExport name'));
      await page.getByLabel('MirrorExport name').fill('smoke-created-export');
      await page.getByRole('textbox', { name: 'Destination registry', exact: true }).fill('registry.airgap.example.com/smoke');

      await page.getByRole('tab', { name: 'Mirror Content' }).click();
      await button(page, '+ Add selected').click();
      const chInput = page.getByLabel('Channel name 1');
      await visible(chInput);
      await chInput.click();
      await chInput.fill('');
      await page.keyboard.type('fast-4.19');
      assert.equal(await chInput.inputValue(), 'fast-4.19',
        'Release channel name input lost focus while typing character by character');

      await page.getByRole('tab', { name: /^Operators/ }).click();
      await button(page, '+ Add catalog').click();
      await page.getByLabel('Catalog image 1').fill('registry.redhat.io/redhat/redhat-operator-index:v4.18');
      await page.getByLabel('Add package for catalog 1').fill('web-terminal');
      await button(page, '+ Add package').click();
      const pkgChannels = page.getByLabel('Channels for web-terminal');
      await visible(pkgChannels);
      await pkgChannels.click();
      await page.keyboard.type('fast, stable');
      assert.equal(await pkgChannels.inputValue(), 'fast, stable',
        'Package channels input dropped trailing comma while typing');

      await page.getByRole('tab', { name: 'YAML Preview' }).click();
      await text(page, 'fast-4.19');
      await text(page, 'name: stable');

      const createResp = page.waitForResponse((r) => r.request().method() === 'POST' && r.url().endsWith('/api/v1/exports'));
      await button(page, 'Create MirrorExport').click();
      assert.equal((await createResp).status(), 201, 'Create MirrorExport API call failed');
      await text(page, 'MirrorExport "smoke-created-export" created');

      // Open the newly created export and edit its destination registry.
      await page.getByRole('link', { name: 'Open smoke-created-export' }).click();
      await visible(page.getByRole('heading', { name: 'smoke-created-export', exact: true }));
      await page.getByRole('tab', { name: 'Configuration' }).click();
      const editDest = page.getByRole('textbox', { name: 'Destination registry', exact: true });
      await visible(editDest);
      await editDest.fill('registry.airgap.example.com/smoke-edited');
      const updateResp = page.waitForResponse((r) => r.request().method() === 'PUT' && r.url().endsWith('/api/v1/exports/smoke-created-export'));
      await button(page, 'Save changes').click();
      assert.equal((await updateResp).status(), 200, 'Update MirrorExport API call failed');
      await text(page, 'Configuration saved');
      await text(page, 'registry.airgap.example.com/smoke-edited');
    },
  },
  {
    path: '/oc-mirror/exports/demo-export', title: 'demo-export', body: 'registry.airgap.example.com/mirror',
    interact: async (page) => {
      await tabs(page, [
        [/^Artifacts/, 'manifest.json'],
        [/^Configuration$/, 'Destination registry'],
        [/^Overview$/, 'Render status'],
      ]);

      // Finding 2: preview an artifact, update the artifacts ConfigMap, refresh, and verify new content is delivered.
      await page.getByRole('tab', { name: /^Artifacts/ }).click();
      const manifestRow = page.locator('.mirror-resource-row').filter({ hasText: 'manifest.json' });
      await visible(manifestRow);
      await manifestRow.getByTitle('Preview artifact').click();
      await visible(manifestRow.locator('pre').filter({ hasText: 'registry.example.com/demo/pause:latest' }));

      const updatedManifest = JSON.stringify({
        images: [
          {
            source: 'registry.example.com/demo/rerendered:v2',
            destination: 'registry.airgap.example.com/mirror/demo/rerendered:v2',
            origin: 'additional',
          },
        ],
      }, null, 2);
      kubectl(['patch', 'configmap', 'demo-export-artifacts', '-n', 'oc-mirror-demo', '--type=merge', '-p',
        JSON.stringify({ data: { 'manifest.json': updatedManifest } })]);

      const refreshArtifacts = page.waitForResponse((r) => r.request().method() === 'GET' && r.url().endsWith('/api/v1/exports/demo-export'));
      await button(page, 'Refresh').click();
      assert.equal((await refreshArtifacts).status(), 200, 'Refresh after ConfigMap update failed');
      await visible(manifestRow.locator('pre').filter({ hasText: 'registry.example.com/demo/rerendered:v2' }));

      const [download] = await Promise.all([
        page.waitForEvent('download'),
        manifestRow.getByTitle('Download manifest.json').click(),
      ]);
      const downloadedPath = await download.path();
      assert(downloadedPath, 'Artifact download did not produce a file');
      const downloadedContent = await readFile(downloadedPath, 'utf8');
      assert(downloadedContent.includes('registry.example.com/demo/rerendered:v2'),
        'Downloaded artifact delivered stale content after ConfigMap update');

      // Finding 1: unsaved edits must survive status updates / polling refreshes.
      await page.getByRole('tab', { name: 'Configuration' }).click();
      const destInput = page.getByRole('textbox', { name: 'Destination registry', exact: true });
      await visible(destInput);
      await destInput.fill('registry.airgap.example.com/unsaved-edit');

      kubectl(['patch', 'mirrorexport', 'demo-export', '-n', 'oc-mirror-demo', '--subresource=status', '--type=merge', '-p',
        JSON.stringify({ status: { totalImages: 7 } })]);

      const refreshStatus = page.waitForResponse((r) => r.request().method() === 'GET' && r.url().endsWith('/api/v1/exports/demo-export'));
      await button(page, 'Refresh').click();
      assert.equal((await refreshStatus).status(), 200, 'Refresh after status patch failed');
      assert.equal(await destInput.inputValue(), 'registry.airgap.example.com/unsaved-edit',
        'Unsaved editor input was lost after status update / refresh');
    },
  },
  { path: `${PREFIX}/failures`, title: 'Pending & Failed Images — demo-target', body: 'Smoke fixture registry unavailable', toolbar: true },
  {
    path: PREFIX, title: 'demo-target', body: 'registry.example.com/mirror',
    interact: async (page) => {
      await tabs(page, [
        [/^Resources$/, 'IDMS'], [/^Catalogs$/, 'index-v1'],
        [/^Settings$/, 'Registry'],
      ]);
      // Saving one settings card must preserve unsaved input in sibling cards and keep its own success alert.
      const caInput = page.getByLabel('CA bundle ConfigMap name', { exact: true });
      await visible(caInput);
      await caInput.fill('unsaved-ca-draft');
      const retriesInput = page.getByLabel('Max retries', { exact: true });
      await retriesInput.fill('7');
      const patchSpec = page.waitForResponse((r) => r.request().method() === 'PATCH' && r.url().endsWith('/spec'));
      const refreshSpec = page.waitForResponse((r) => r.request().method() === 'GET' && r.url().endsWith('/spec'));
      await button(page, 'Save storage & retries').click();
      assert.equal((await patchSpec).status(), 204, 'Save storage & retries API action failed');
      assert.equal((await refreshSpec).status(), 200, 'Refresh target spec after save failed');
      await text(page, 'Worker storage and retry settings saved.');
      assert.equal(await caInput.inputValue(), 'unsaved-ca-draft', 'Unsaved input in another settings card was discarded');
      // Switching cleanup policy to Delete must warn about architecture pruning on the next reconcile.
      const cleanupSelect = page.getByLabel('Registry cleanup policy', { exact: true });
      await visible(cleanupSelect);
      await cleanupSelect.selectOption('Delete');
      await dialog(page, {
        opener: 'Save cleanup policy',
        title: 'Enable registry deletion on cleanup?',
        body: 'architecture pruning on the next reconcile',
        action: 'Enable Delete policy',
      });
      await tabs(page, [
        [/^Conditions$/, 'Smoke fixture is mirroring'],
        [/^ImageSets/, 'demo-imageset'],
      ]);
      await dialog(page, {
        opener: 'Detach from target', title: 'Detach ImageSet from this target?', body: 'references from other targets will remain',
        action: 'Detach ImageSet', row: 'demo-imageset',
      });
      await button(page.getByRole('row').filter({ hasText: 'demo-imageset' }), 'Recollect').click();
      await text(page, 'Recollect requested for ImageSet');
      await tabs(page, [[/^Overview$/, 'Mirror progress']]);
    },
  },
  {
    path: IMAGESET, title: 'demo-imageset', body: 'Mirroring progress',
    interact: async (page) => {
      await tabs(page, [
        [/^Catalogs$/, 'Operator catalogs'], [/^Operators/, 'Operator catalogs (spec)'],
        [/^Helm/, 'Helm chart repositories'], [/^Additional Images/, 'Individual images mirrored as-is'],
        [/^Blocked Images/, 'No blocked images configured.'],
      ]);
      // Set catalog signature verification, save, reload, and verify it persists.
      await page.getByRole('tab', { name: /^Operators/ }).click();
      await text(page, 'Operator catalogs (spec)');
      const sigCheckbox = page.getByLabel('Verify catalog signature (cosign public key Secret)');
      await visible(sigCheckbox);
      await sigCheckbox.check();
      const sigSecret = page.getByLabel('Public key Secret name for registry.example.com/demo/index:v1');
      const sigKey = page.getByLabel('Secret key for registry.example.com/demo/index:v1');
      await visible(sigSecret);
      await sigSecret.fill('demo-catalog-key');
      await sigKey.fill('cosign.pub');
      await contrastEvidence(page, page.locator('.mirror-ui'), 'operators signature verification');
      const opSaveResp = page.waitForResponse((r) => r.request().method() === 'PATCH' && r.url().endsWith('/operators'));
      const opReloadResp = page.waitForResponse((r) => r.request().method() === 'GET' && r.url().endsWith('/operators'));
      await button(page, 'Save').click();
      assert.equal((await opSaveResp).status(), 204, 'Operators signature verification save failed');
      assert.equal((await opReloadResp).status(), 200, 'Operators reload after save failed');
      await page.reload({ waitUntil: 'domcontentloaded' });
      await visible(page.getByRole('heading', { name: 'demo-imageset', exact: true }));
      await page.getByRole('tab', { name: /^Operators/ }).click();
      await visible(sigSecret);
      assert.equal(await sigCheckbox.isChecked(), true, 'Signature verification checkbox did not persist after reload');
      assert.equal(await sigSecret.inputValue(), 'demo-catalog-key', 'Signature verification Secret name did not persist after reload');
      assert.equal(await sigKey.inputValue(), 'cosign.pub', 'Signature verification Secret key did not persist after reload');
      await tabs(page, [[/^Overview$/, 'Mirroring progress']]);
      await dialog(page, {
        opener: 'Force Resync', title: 'Force resync this ImageSet?',
        body: 'Unlike Recollect, this also transfers images already marked as mirrored.',
        action: 'Force Resync', confirm: true,
      });
      await button(page, 'Recollect').click();
      await text(page, 'Recollect requested.');
    },
  },
  {
    path: `${CONTENT}/catalogs/index-v1`, title: 'index-v1', body: 'demo-operator',
    interact: async (page) => {
      const rows = page.locator('.mirror-dual-row');
      await rows.first().hover();
      await contrastEvidence(page, page.locator('.mirror-ui'), 'catalog row hover');
      await rows.first().click();
      await rows.last().click();
      await contrastEvidence(page, page.locator('.mirror-ui'), 'catalog rows selected');
      await button(page, 'Expand').last().click();
      await button(page, 'Expand').first().click();
      await text(page, 'stable');
      await contrastEvidence(page, page.locator('.mirror-ui'), 'catalog expanded channels and native version selects');
      const remove = page.getByTitle('«Remove all', { exact: true });
      await remove.hover();
      await page.waitForTimeout(150); // Allow the action's short CSS color transition.
      await contrastEvidence(page, page.locator('.mirror-ui'), 'catalog action hover');
      await page.screenshot({ path: path.join(ARTIFACTS, 'catalog-selected-expanded-hover.png'), fullPage: true });
      await button(page, 'Collapse').first().click();
      await remove.click();
      await visible(button(page, 'Save changes').first());
      await button(page, 'Cancel').last().click();
      await button(page, 'Save changes').first().waitFor({ state: 'hidden' });
      // Set defaultChannel and previousVersions, save, reload, and verify both persist.
      const defaultChannel = page.getByLabel('Default channel for demo-operator');
      if (!(await defaultChannel.isVisible())) await button(page, 'Expand').last().click();
      await visible(defaultChannel);
      await defaultChannel.selectOption('fast');
      const prevVersions = page.getByLabel('Previous versions for demo-operator');
      await visible(prevVersions);
      await prevVersions.fill('2');
      await contrastEvidence(page, page.locator('.mirror-ui'), 'catalog defaultChannel and previousVersions');
      const pkgSaveResp = page.waitForResponse((r) => r.request().method() === 'PATCH' && r.url().endsWith('/packages'));
      await button(page, 'Save changes').first().click();
      assert.equal((await pkgSaveResp).status(), 204, 'Catalog package options save failed');
      await text(page, 'Saved —');
      await page.reload({ waitUntil: 'domcontentloaded' });
      await visible(page.getByRole('heading', { name: 'index-v1', exact: true }));
      await text(page, 'demo-operator');
      await button(page, 'Expand').last().click();
      await visible(defaultChannel);
      assert.equal(await defaultChannel.inputValue(), 'fast', 'Default channel override did not persist after reload');
      assert.equal(await prevVersions.inputValue(), '2', 'Previous versions did not persist after reload');
    },
  },
  { path: `${CONTENT}/releases`, title: 'Release Browser — demo-imageset', body: 'Available OCP Channels' },
  // Create and attach dialogs run before destructive detach so each theme
  // exercises creation, contrast, and status-resilient attach against the real API.
  {
    path: '/oc-mirror/imagesets', title: 'ImageSets', body: 'demo-imageset',
    interact: async (page) => {
      await button(page, 'Create ImageSet').click();
      const modal = page.getByRole('dialog', { name: 'Create ImageSet', exact: true });
      await visible(modal);
      await visible(modal.getByRole('heading', { name: 'Create ImageSet', exact: true }));
      const footer = modal.locator('[class*="modal-box__footer"]');
      await visible(footer);
      await visible(button(footer, 'Create ImageSet'));
      await visible(button(footer, 'Cancel'));
      await contrastEvidence(page, modal, 'dialog Create ImageSet');
      await page.screenshot({ path: path.join(ARTIFACTS, 'dialog-Create_ImageSet.png'), fullPage: true });
      await modal.locator('#create-is-namespace').fill('oc-mirror-demo');
      await modal.locator('#create-is-name').fill('smoke-imageset');
      await modal.locator('#create-is-additional-images').fill('registry.example.com/demo/smoke:latest');
      const created = page.waitForResponse((r) => r.request().method() === 'POST' && r.url().endsWith('/api/v1/imagesets'));
      await button(footer, 'Create ImageSet').click();
      assert.equal((await created).status(), 201, 'Create ImageSet API action failed');
      await modal.waitFor({ state: 'hidden' });
      await visible(page.getByRole('row').filter({ hasText: 'smoke-imageset' }));
    },
  },
  {
    path: '/oc-mirror/targets', title: 'Mirror Targets', body: 'demo-target',
    interact: async (page) => {
      await button(page, 'Create Mirror Target').click();
      const modal = page.getByRole('dialog', { name: 'Create Mirror Target', exact: true });
      await visible(modal);
      await visible(modal.getByRole('heading', { name: 'Create Mirror Target', exact: true }));
      const footer = modal.locator('[class*="modal-box__footer"]');
      await visible(footer);
      await visible(button(footer, 'Create Mirror Target'));
      await visible(button(footer, 'Cancel'));
      await contrastEvidence(page, modal, 'dialog Create Mirror Target');
      await page.screenshot({ path: path.join(ARTIFACTS, 'dialog-Create_Mirror_Target.png'), fullPage: true });
      await modal.locator('#create-mt-namespace').fill('oc-mirror-demo');
      await modal.locator('#create-mt-name').fill('smoke-target');
      await modal.locator('#create-mt-registry').fill('registry.example.com/smoke-mirror');
      const created = page.waitForResponse((r) => r.request().method() === 'POST' && r.url().endsWith('/api/v1/targets'));
      await button(footer, 'Create Mirror Target').click();
      assert.equal((await created).status(), 201, 'Create Mirror Target API action failed');
      await modal.waitFor({ state: 'hidden' });
      await visible(page.getByRole('row').filter({ hasText: 'smoke-target' }));
    },
  },
  {
    path: PREFIX, title: 'demo-target', body: 'registry.example.com/mirror',
    interact: async (page) => {
      await tabs(page, [[/^ImageSets/, 'demo-imageset']]);
      await button(page, 'Attach ImageSet').click();
      const modal = page.getByRole('dialog', { name: 'Attach existing ImageSet', exact: true });
      await visible(modal);
      await visible(modal.getByRole('heading', { name: 'Attach existing ImageSet', exact: true }));
      const footer = modal.locator('[class*="modal-box__footer"]');
      await visible(footer);
      await visible(button(footer, 'Attach ImageSet'));
      await visible(button(footer, 'Cancel'));
      const select = modal.locator('#attach-imageset-select');
      await visible(select);
      await select.selectOption('unbound-imageset');
      await contrastEvidence(page, modal, 'dialog Attach existing ImageSet');
      await page.screenshot({ path: path.join(ARTIFACTS, 'dialog-Attach_existing_ImageSet.png'), fullPage: true });
      // Bump target status so resourceVersion changes while generation stays unchanged.
      bumpTargetStatus('demo-target');
      const attached = page.waitForResponse((r) => r.request().method() === 'PATCH'
        && r.url().endsWith('/unbound-imageset/attach'));
      await button(footer, 'Attach ImageSet').click();
      assert.equal((await attached).status(), 204, 'Attach ImageSet API action failed after status update');
      await modal.waitFor({ state: 'hidden' });
      await visible(page.getByRole('row').filter({ hasText: 'unbound-imageset' }));
    },
  },
  // Destructive confirmation runs last, after all pages using this fixture.
  {
    path: PREFIX, title: 'demo-target', body: 'registry.example.com/mirror',
    interact: async (page) => {
      await tabs(page, [[/^ImageSets/, 'demo-imageset']]);
      await dialog(page, {
        opener: 'Detach from target', title: 'Detach ImageSet from this target?', body: 'references from other targets will remain',
        action: 'Detach ImageSet', row: 'demo-imageset', confirm: true,
      });
      await page.getByRole('row').filter({ hasText: 'demo-imageset' }).waitFor({ state: 'hidden' });
      await page.goto(`${BASE_URL}/oc-mirror/imagesets`, { waitUntil: 'domcontentloaded' });
      await visible(page.getByRole('row').filter({ hasText: 'demo-imageset' }).getByText('Unbound', { exact: true }));
    },
  },
];

async function checkPage(context, spec, theme) {
  const page = await context.newPage();
  // Authentication is disabled only in the console shell. The real resource
  // API still requires a caller token for writes; never mock its responses.
  if (process.env.SMOKE_BEARER_TOKEN) {
    await page.route('**/api/proxy/plugin/oc-mirror-operator/resourceapi/**', (route) => route.continue({
      headers: { ...route.request().headers(), 'X-Forwarded-Access-Token': process.env.SMOKE_BEARER_TOKEN },
    }));
  }
  const fatal = [];
  const noise = [];
  page.on('pageerror', (err) => fatal.push(`[pageerror] ${err.message}`));
  page.on('console', (msg) => {
    if (msg.type() === 'error') {
      (PLUGIN_SIGNAL.test(msg.text()) ? fatal : noise).push(`[console.error] ${msg.text()}`);
    }
  });
  page.on('response', (resp) => {
    if (!resp.ok()) {
      (PLUGIN_SIGNAL.test(resp.url()) ? fatal : noise).push(`[response ${resp.status()}] ${resp.url()}`);
    }
  });
  page.on('requestfailed', (req) => {
    if (PLUGIN_SIGNAL.test(req.url())) fatal.push(`[requestfailed] ${req.url()} ${req.failure()?.errorText}`);
  });
  console.log(`Checking ${spec.path}`);
  const screenshot = path.join(ARTIFACTS, `plugin-smoke-${spec.path.replace(/\W+/g, '_')}.png`);
  try {
    // Console watch requests can remain open: networkidle is not a rendering signal.
    await page.goto(`${BASE_URL}${spec.path}`, { waitUntil: 'domcontentloaded', timeout: 60_000 });
    const heading = page.getByRole('heading', { name: spec.title, exact: true });
    // Newer console releases show a first-visit tour in a blocking modal.
    const skipTour = button(page, 'Skip tour');
    await visible(heading.or(skipTour).first());
    if (await skipTour.isVisible()) await skipTour.click();
    await visible(heading);
    await text(page, spec.body);
    await themeState(page, theme);
    await contrastEvidence(page, page.locator('.mirror-ui'), 'page');
    if (spec.toolbar) {
      await toolbarSpacing(page);
      const refresh = button(page, 'Refresh');
      await refresh.hover();
      await contrastEvidence(page, page.locator('.mirror-ui'), 'refresh hover');
      // Refresh disables the button until its request returns; measuring in
      // between, or during the colour transition back, reports a false contrast.
      await Promise.all([
        page.waitForResponse((r) => /\/resourceapi\//.test(r.url()) && r.request().method() === 'GET'),
        refresh.click(),
      ]);
      await text(page, spec.body);
      await settled(page, refresh);
      await page.setViewportSize({ width: 760, height: 900 });
      await toolbarSpacing(page);
      await settled(page, refresh);
      await contrastEvidence(page, page.locator('.mirror-ui'), 'narrow filter toolbar');
      await page.screenshot({ path: path.join(ARTIFACTS, `narrow-${spec.path.replace(/\W+/g, '_')}.png`), fullPage: true });
      await page.setViewportSize({ width: 1280, height: 720 });
    }
    if (spec.interact) await spec.interact(page);
    await page.waitForTimeout(500);
  } catch (err) {
    fatal.push(`[assertion] ${err.stack || err.message}`);
  }
  await page.screenshot({ path: screenshot, fullPage: true }).catch((err) => fatal.push(`[screenshot] ${err.message}`));
  await page.close();
  return { path: spec.path, title: spec.title, fatal, noise, screenshot };
}

async function main() {
  await mkdir(ARTIFACT_ROOT, { recursive: true });
  const browser = await chromium.launch();
  const results = [];
  try {
    for (const theme of ['light', 'dark']) {
      ARTIFACTS = path.join(ARTIFACT_ROOT, theme);
      themeEvidence = [];
      await mkdir(ARTIFACTS, { recursive: true });
      reseed();
      // OpenShift 5.0 shows the guided-tour modal unless the console's own
      // integration-test user agent marks the session as automated.
      const context = await browser.newContext({
        colorScheme: theme === 'dark' ? 'light' : 'dark',
        userAgent: 'ConsoleIntegrationTestEnvironment',
      });
      let preference;
      try {
        preference = await chooseTheme(context, theme);
        for (const spec of PAGES) results.push({ theme, ...await checkPage(context, spec, theme) });
      } catch (err) {
        results.push({ theme, title: 'Console preference', fatal: [err.stack || err.message], noise: [] });
      } finally {
        await writeFile(path.join(ARTIFACTS, 'theme-evidence.json'), JSON.stringify({ preference, measurements: themeEvidence,
          nativePopupLimitation: 'Computed select/option colors and color-scheme are checked; OS-rendered popup pixels are not proven by headless Chromium.' }, null, 2));
        await context.close();
      }
    }
  } finally {
    await browser.close();
  }
  await writeFile(path.join(ARTIFACT_ROOT, 'results.json'), JSON.stringify({
    consoleVersion: process.env.CONSOLE_VERSION || 'unspecified', baseURL: BASE_URL, results,
  }, null, 2));
  for (const result of results) {
    console.log(`${result.fatal.length ? 'FAIL' : 'OK'}: ${result.theme} ${result.title} (${result.noise.length} console-shell errors ignored)`);
    for (const err of result.fatal) console.error(err);
  }
  assert(!results.some((r) => r.fatal.length), 'Plugin smoke test failed; see artifacts/results.json and screenshots');
  console.log('Plugin smoke passed: light and dark against opposite OS themes, all eight routes, tabs, contrast, dialogs and actions.');
}

main().catch((err) => {
  console.error(err);
  process.exitCode = 1;
});
