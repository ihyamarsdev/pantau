import { test } from '@e2e-dev/web';
import { expect } from 'e2e';
import { initApp } from './helpers.js';

// Runs against the real /api/notes and the built-in vault (<data>/notes): no external notes app is involved.
test('notes: backlinks, a rename that updates links, tag search and the vault form work on plain Markdown files', async ({ app, screen, browser }) => {
  await app.open('/');
  await initApp(screen, browser);
  await browser.locator('#navItemNotes').click();
  await expect(browser.locator('#ntVault')).toContainText('notes');

  // Two notes, written the way the editor saves them.
  await browser.evaluate(async (notes: { path: string; content: string }[]) => {
    for (const n of notes) {
      const r = await fetch('/api/notes/note', { method: 'PUT', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ...n, mode: 'create' }) });
      if (!r.ok) throw new Error(await r.text());
    }
  }, [{ path: 'Alpha.md', content: '# Alpha\nsee [[Beta]] and [[Beta|the plan]] #ops\n' }, { path: 'plans/Beta.md', content: '# Beta\n## Steps\n' }]);
  await browser.locator('.nt-ribbon button[title="Refresh"]').click();

  // The right pane of Beta lists Alpha as a backlink (two links) and Beta's own outline.
  await browser.locator('#ntTree [data-path="plans"]').click();
  await browser.locator('#ntTree [data-path="plans/Beta.md"]').click();
  await expect(browser.locator('#ntRight')).toContainText('Alpha');
  await expect(browser.locator('#ntRight')).toContainText('Steps');

  // Renaming Beta from its title rewrites both links in Alpha, alias kept.
  await browser.locator('#ntTitle').fill('Gamma');
  await browser.evaluate(() => (document.getElementById('ntTitle') as HTMLInputElement).blur(), null);
  await expect(browser.locator('#ntTree [data-path="plans/Gamma.md"]')).toBeVisible();
  const alpha = await browser.evaluate(async () => (await (await fetch('/api/notes/note?path=Alpha.md')).json()).content as string, null);
  expect(alpha).toBe('# Alpha\nsee [[Gamma]] and [[Gamma|the plan]] #ops\n');
  await browser.locator('#ntTree [data-path="Alpha.md"]').click();
  await expect(browser.locator('#ntRight')).toContainText('Gamma');
  await expect(browser.locator('#ntRight')).toContainText('#ops');

  // Search understands tag: and finds only the tagged note.
  await browser.locator('.nt-ribbon [data-side="search"]').click();
  await browser.locator('#ntSearchInput').fill('tag:#ops');
  await expect(browser.locator('#ntSearchResults')).toContainText('Alpha');
  await expect(browser.locator('#ntSearchResults')).not.toContainText('plans');

  // A vault must be an absolute folder on the server; a refused one leaves the form open.
  await browser.locator('#ntVaultMenu').click();
  await browser.locator('#ntMenu button:first-child').click();
  await browser.locator('#ntVaultName').fill('work');
  await browser.locator('#ntVaultPath').fill('relative/folder');
  await browser.locator('#ntVaultAdd').click();
  await expect(browser.locator('#toastContainer')).toContainText('absolute');
  await expect(browser.locator('#ntVaultForm')).toBeVisible();
});
