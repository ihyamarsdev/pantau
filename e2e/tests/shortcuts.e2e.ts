import { test } from '@e2e-dev/web';
import { expect } from 'e2e';
import { initApp } from './helpers.js';

// Runs against the real /api/shortcuts, so it also proves the list is stored on the server.
test('shortcuts: a custom shortcut is added to its group, survives a reload, and can be edited and deleted', async ({ app, screen, browser }) => {
  await app.open('/');
  await initApp(screen, browser);
  const section = browser.locator('#sectionShortcuts');
  const tile = browser.locator('#sectionShortcuts a[href="https://grafana.example.com"]');
  const modal = browser.locator('#scModal');

  // A bare domain is saved as an https address.
  await browser.locator('#navItemShortcuts').click();
  await browser.locator('[data-sc-add]').click();
  await browser.locator('#scName').fill('Grafana');
  await browser.locator('#scUrl').fill('grafana.example.com');
  await browser.locator('#scGroup').fill('Monitoring');
  await browser.locator('#scSave').click();
  await expect(tile).toContainText('Grafana');
  await expect(section).toContainText('Monitoring');

  // An address that is not a web address is refused and the dialog stays open.
  await browser.locator('[data-sc-add]').click();
  await browser.locator('#scName').fill('Files');
  await browser.locator('#scUrl').fill('ftp://files.example.com');
  await browser.locator('#scSave').click();
  await expect(browser.locator('#toastContainer')).toContainText('http:// or https://');
  await expect(modal).toBeVisible();
  await screen.getByRole('button', 'Cancel').click();
  await expect(section).not.toContainText('Files');

  // The shortcut is stored on the server: still there after a reload.
  await browser.reload();
  await initApp(screen, browser);
  await browser.locator('#navItemShortcuts').click();
  await expect(tile).toBeVisible();

  // An edited tile shows the favicon of its new site. The app answers on localhost too, which is another origin
  // than 127.0.0.1, so the image only loads when the page's CSP allows images from other sites.
  const moved = browser.locator('#sectionShortcuts a[href="http://localhost:18199/"]');
  await browser.locator('[data-sc-menu="0"]').click();
  await browser.locator('#dockerActionMenu .dropdown-item:first-child').click();
  await browser.locator('#scName').fill('Grafana Prod');
  await browser.locator('#scUrl').fill('http://localhost:18199/');
  await browser.locator('#scSave').click();
  await expect(moved).toContainText('Grafana Prod');
  await expect(browser.locator('#sectionShortcuts img[src="http://localhost:18199/favicon.ico"]')).toBeVisible();

  await browser.locator('[data-sc-menu="0"]').click();
  await browser.locator('#dockerActionMenu .dropdown-item.danger').click();
  await browser.locator('#confirmModalBtn').click();
  await expect(moved).toBeHidden();
  await browser.reload();
  await initApp(screen, browser);
  await browser.locator('#navItemShortcuts').click();
  await expect(browser.locator('[data-sc-add]')).toBeVisible();
  await expect(moved).toBeHidden();
});

test('shortcuts: the filter narrows the tiles, a group folds, a tile moves within its group, and the palette finds a shortcut', async ({ app, screen, browser }) => {
  await app.open('/');
  await initApp(screen, browser);
  await browser.locator('#navItemShortcuts').click();
  for (const name of ['Alpha', 'Beta']) {
    await browser.locator('[data-sc-add]').click();
    await browser.locator('#scName').fill(name);
    await browser.locator('#scUrl').fill(name.toLowerCase() + '.example.com');
    await browser.locator('#scGroup').fill('Team');
    await browser.locator('#scSave').click();
    await expect(browser.locator('#scModal')).toBeHidden();
  }
  const alpha = browser.locator('#sectionShortcuts a[href="https://alpha.example.com"]');
  const beta = browser.locator('#sectionShortcuts a[href="https://beta.example.com"]');
  // Other tests may leave their own shortcuts behind, so every step names the group or the tile.
  const first = browser.locator('[data-sc-group="Team"] + .dm-tiles .dm-tile:first-child');
  const menuOf = (name: string) => browser.locator(`[aria-label="Actions: ${name}"]`);
  await expect(first).toContainText('Alpha');

  // The filter matches name, host and group, and keeps the typed text while the tiles are redrawn.
  await browser.locator('#scFilter').fill('beta');
  await expect(beta).toBeVisible();
  await expect(alpha).toBeHidden();
  await browser.locator('#scFilter').fill('nothing-like-this');
  await expect(browser.locator('#scBody')).toContainText('nothing-like-this');
  await browser.locator('#scFilter').fill('');
  await expect(alpha).toBeVisible();

  // A folded group hides its tiles and keeps its count.
  const head = browser.locator('[data-sc-group="Team"]');
  await expect(head).toContainText('2');
  await head.click();
  await expect(alpha).toBeHidden();
  await head.click();
  await expect(alpha).toBeVisible();

  // "Move right" swaps the tile with its neighbour, and the new order is the stored one.
  await menuOf('Alpha').click();
  await browser.locator('#dockerActionMenu .dropdown-item:nth-child(3)').click();
  await expect(first).toContainText('Beta');
  await browser.reload();
  await initApp(screen, browser);
  await browser.locator('#navItemShortcuts').click();
  await expect(first).toContainText('Beta');

  // The command palette lists a shortcut for a typed query.
  await browser.keyboard.press('Control+k');
  await browser.locator('#paletteInput').fill('alpha');
  await expect(browser.locator('#paletteList')).toContainText('alpha.example.com');
  await browser.keyboard.press('Escape');

  for (const name of ['Alpha', 'Beta']) {
    await menuOf(name).click();
    await browser.locator('#dockerActionMenu .dropdown-item.danger').click();
    await browser.locator('#confirmModalBtn').click();
    await expect(menuOf(name)).toBeHidden();
  }
});
