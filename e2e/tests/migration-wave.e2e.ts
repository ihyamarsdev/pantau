import { test } from '@e2e-dev/web';
import { expect } from 'e2e';
import { deleteHosts, initApp, uniqueHostName } from './helpers.js';

// The Migrations board end to end: a wave with a GCP→AWS item, the parity check, a dry-run of the next step, the advance
// to provisioned, and a rollback with its reason. Hosts are created through the API because no real SSH host is
// available to the suite; the steps that need one (the data sync) are covered by the Go tests, not here.
type PageGlobals = { switchSideNav(section: string): void };
type WaveIds = { waveId: number; itemId: number; srcId: number; dstId: number };

test('a migration wave moves a GCP→AWS item through parity, a dry run, advance and rollback', async ({ app, screen, browser }) => {
  const srcName = uniqueHostName('gce-api');
  const dstName = uniqueHostName('ec2-api');
  const waveName = uniqueHostName('wave');

  await app.open('/');
  await initApp(screen, browser);

  // Arrange: two hosts and one wave with one host item, all through the API the board itself uses.
  const ids = (await browser.evaluate(async (args: { srcName: string; dstName: string; waveName: string }) => {
    const post = async (url: string, body: unknown) => {
      const res = await fetch(url, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(body) });
      return res.json();
    };
    const src = await post('/api/hosts', { name: args.srcName, host: '10.9.0.1', port: 22, user: 'root', provider: 'gcp', region: 'asia-southeast2' });
    const dst = await post('/api/hosts', { name: args.dstName, host: '10.9.0.2', port: 22, user: 'root', provider: 'aws', region: 'ap-southeast-3' });
    const wave = await post('/api/migration/waves', { name: args.waveName, source_provider: 'gcp', target_provider: 'aws' });
    const item = await post(`/api/migration/waves/${wave.id}/items`, {
      title: 'api', kind: 'host', source_host_id: src.id, target_host_id: dst.id, target_ref: 'i-0abc',
    });
    return { waveId: wave.id, itemId: item.id, srcId: src.id, dstId: dst.id } as WaveIds;
  }, { srcName, dstName, waveName })) as WaveIds;

  // Act: open the board and find the wave.
  await browser.evaluate(() => { (window as unknown as PageGlobals).switchSideNav('migrations'); return null; });
  await expect(browser.locator('#sectionMigrations')).toBeVisible();
  await browser.locator('.mig-wave-btn:has-text("' + waveName + '")').click();
  const cardSel = '.mig-item[data-item="' + ids.itemId + '"]';
  const card = browser.locator(cardSel);
  await expect(card).toBeVisible();
  await expect(browser.locator(cardSel + ' .mig-status-pill')).toHaveText('Planned');

  // The parity check runs against two hosts with no inspection data, so it reports gaps, and the board shows them.
  await browser.locator(cardSel + ' button:has-text("Check Parity")').click();
  await expect(browser.locator(cardSel + ' .mig-verdict')).toBeVisible();

  // A dry run of the next step changes nothing and says whether the move is allowed.
  await browser.locator(cardSel + ' button:has-text("Dry-Run Next Step")').click();
  await expect(browser.locator(cardSel + ' .mig-notice')).toContainText('Dry run');
  await expect(browser.locator(cardSel + ' .mig-status-pill')).toHaveText('Planned');

  // Advance to provisioned: the item has a target, so the move goes through.
  await browser.locator(cardSel + ' button:has-text("Advance State")').click();
  await expect(browser.locator(cardSel + ' .mig-status-pill')).toHaveText('Provisioned');

  // The DNS cutover preview is a dry run: with no Cloudflare account chosen it reports why the cutover is blocked,
  // and it changes nothing. The live cutover needs a real zone, so the suite only checks the preview.
  const preview = (await browser.evaluate(async (itemId: number) => {
    const res = await fetch('/api/migration/items/' + itemId + '/cutover-dns', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ dry_run: true }),
    });
    return res.json();
  }, ids.itemId)) as { plan: { allowed: boolean; blockers: string[] } };
  expect(preview.plan.allowed).toBe(false);
  expect(preview.plan.blockers.length).toBeGreaterThan(0);

  // A rollback needs a reason; with one, the item is rolled back and the board says so.
  await browser.locator(cardSel + ' button:has-text("Rollback")').click();
  await expect(browser.locator(cardSel + ' .mig-notice')).toContainText('reason');
  await browser.locator(cardSel + ' input[id^="mig-rb-"]').fill('target instance failed its health check');
  // The board asks the operator to confirm a rollback. The browser dialog is answered here, as the operator would.
  await browser.evaluate(() => { window.confirm = () => true; return null; });
  await browser.locator(cardSel + ' button:has-text("Rollback")').click();
  await expect(browser.locator(cardSel + ' .mig-status-pill')).toHaveText('Rolled Back');

  // Clean up the wave and the hosts this test created, so the next test starts from a clean board.
  await browser.evaluate(async (waveId: number) => {
    await fetch('/api/migration/waves/' + waveId, { method: 'DELETE' });
  }, ids.waveId);
  await deleteHosts(browser, [srcName, dstName]);
});
