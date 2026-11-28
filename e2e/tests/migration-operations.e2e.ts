import { test } from '@e2e-dev/web';
import { expect } from 'e2e';
import { deleteHosts, initApp, uniqueHostName } from './helpers.js';

// The migration board's operations: the Sync Data drawer (dry run, then an execution streamed as events), the parity
// findings with their stale and missing-reference warnings, and the DNS cutover and rollback with preview and confirm.
// The provider calls are stubbed at the route level, so the suite never touches Cloudflare, S3 or a database.
type PageGlobals = { switchSideNav(section: string): void };

const CARD = (id: number) => '.mig-item[data-item="' + id + '"]';

async function openBoard(browser: any, waveName: string): Promise<void> {
  await browser.evaluate(() => { (window as unknown as PageGlobals).switchSideNav('migrations'); return null; });
  await expect(browser.locator('#sectionMigrations')).toBeVisible();
  await browser.locator('.mig-wave-btn:has-text("' + waveName + '")').click();
}

test('the sync drawer previews a copy, then runs it and shows the result from the event stream', async ({ app, screen, browser }) => {
  const waveName = uniqueHostName('wave-sync');
  await app.open('/');
  await initApp(screen, browser);
  const waveId = (await browser.evaluate(async (name: string) => {
    const res = await fetch('/api/migration/waves', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, source_provider: 'gcp', target_provider: 'aws' }) });
    return (await res.json()).id as number;
  }, waveName)) as number;
  const itemId = (await browser.evaluate(async (wid: number) => {
    const res = await fetch('/api/migration/waves/' + wid + '/items', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ title: 'exports', kind: 'storage' }) });
    return (await res.json()).id as number;
  }, waveId)) as number;

  await browser.route('**/api/migration/items/*/sync-data', async (route) => {
    const body = JSON.parse(route.request.postData ?? '{}') as { dry_run?: boolean };
    if (body.dry_run) {
      await route.fulfill({ json: { dry_run: true, mode: 'object_storage', report: { total: 2, new: ['exports/a.csv'], changed: [], same: 1, new_bytes: 10 } } });
      return;
    }
    await route.fulfill({ status: 200, contentType: 'text/event-stream',
      body: 'event: started\ndata: {"mode":"object_storage"}\n\nevent: result\ndata: {"mode":"object_storage","report":{"copied":1,"verified":1,"failed":[]}}\n\n' });
  });

  await openBoard(browser, waveName);
  await browser.locator(CARD(itemId) + ' button:has-text("Sync data")').click();
  await expect(browser.locator('#migDrawer .mig-drawer')).toBeVisible();
  await browser.locator('#migDrawer button:has-text("Dry run")').click();
  await expect(browser.locator('#migDrawer .mig-sync-out')).toContainText('exports/a.csv');

  // The execution stays locked until the operator confirms.
  await expect(browser.locator('#migDrawer #sy-run')).toBeDisabled();
  await browser.locator('#migDrawer #sy-confirm').click();
  await expect(browser.locator('#migDrawer #sy-run')).toBeEnabled();
  await browser.locator('#migDrawer #sy-run').click();
  await expect(browser.locator('#migDrawer .mig-sync-out')).toContainText('Sync finished');

  await browser.unrouteAll();
  await browser.evaluate(async (wid: number) => { await fetch('/api/migration/waves/' + wid, { method: 'DELETE' }); }, waveId);
});

test('the board shows parity findings and warns when the parity is out of date or a reference is missing', async ({ app, screen, browser }) => {
  const waveName = uniqueHostName('wave-parity');
  await app.open('/');
  await initApp(screen, browser);
  const waveId = (await browser.evaluate(async (name: string) => {
    const res = await fetch('/api/migration/waves', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, source_provider: 'gcp', target_provider: 'aws' }) });
    return (await res.json()).id as number;
  }, waveName)) as number;

  // The wave view is stubbed with one item that carries a stale parity verdict and a deleted target host.
  const item = {
    id: 4242, wave_id: waveId, title: 'api', kind: 'host', status: 'provisioned', cf_zone_id: '', cf_record_name: '',
    source_host_id: 1, target_host_id: 2, rollback_plan: 'point DNS back',
    parity_stale: true, missing_reference: true, missing_references: ['target host 2 no longer exists'],
    last_parity_json: JSON.stringify({ verdict: 'gaps', findings: [
      { area: 'services', subject: 'postgresql', severity: 'missing', detail: 'active on the source, not active on the target' },
      { area: 'capacity', subject: 'cpu', severity: 'underprovisioned', detail: 'target has 2 cores, source has 4' },
    ] }),
  };
  await browser.route('**/api/migration/waves/' + waveId, async (route) => {
    await route.fulfill({ json: { wave: { id: waveId, name: waveName, status: 'provisioned', source_provider: 'gcp', target_provider: 'aws' }, items: [item] } });
  });

  await openBoard(browser, waveName);
  await expect(browser.locator(CARD(4242) + ' .mig-warn')).toContainText('out of date');
  await expect(browser.locator(CARD(4242) + ' .mig-warn')).toContainText('target host 2 no longer exists');
  await expect(browser.locator(CARD(4242) + ' .mig-verdict')).toHaveText('Gaps found');
  await expect(browser.locator(CARD(4242) + ' .mig-findings tr.sev-missing')).toHaveCount(1);
  await expect(browser.locator(CARD(4242) + ' .mig-findings tr.sev-underprovisioned')).toHaveCount(1);

  await browser.unrouteAll();
  await browser.evaluate(async (wid: number) => { await fetch('/api/migration/waves/' + wid, { method: 'DELETE' }); }, waveId);
});

test('the DNS cutover previews the change and applies it only after confirmation, and rollback restores the previous record', async ({ app, screen, browser }) => {
  const waveName = uniqueHostName('wave-dns');
  await app.open('/');
  await initApp(screen, browser);
  const waveId = (await browser.evaluate(async (name: string) => {
    const res = await fetch('/api/migration/waves', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ name, source_provider: 'gcp', target_provider: 'aws' }) });
    return (await res.json()).id as number;
  }, waveName)) as number;

  const item = {
    id: 5151, wave_id: waveId, title: 'api', kind: 'host', status: 'verified', rollback_plan: 'point DNS back',
    cf_zone_id: '0123456789abcdef0123456789abcdef', cf_record_name: 'api.example.com', target_ref: '127.0.0.1',
    parity_stale: false, missing_references: [], missing_reference: false, last_parity_json: '',
  };
  await browser.route('**/api/migration/waves/' + waveId, async (route) => {
    await route.fulfill({ json: { wave: { id: waveId, name: waveName, status: 'verified', source_provider: 'gcp', target_provider: 'aws' }, items: [item] } });
  });
  await browser.route('**/api/cloudflare/accounts', async (route) => {
    await route.fulfill({ json: [{ id: 7, name: 'cf-main' }] });
  });
  const plan = {
    current: { type: 'A', content: '10.1.1.1', ttl: 300, proxied: true },
    next: { type: 'A', content: '127.0.0.1', ttl: 300, proxied: true },
    blockers: [], allowed: true, health: { tcp_ok: true, http_status: 200 },
  };
  await browser.route('**/api/migration/items/5151/cutover-dns', async (route) => {
    const body = JSON.parse(route.request.postData ?? '{}') as { dry_run?: boolean };
    await route.fulfill({ json: body.dry_run ? { dry_run: true, plan } : { status: 'cutover', purge: '', inspection: 'not run' } });
  });
  await browser.route('**/api/migration/items/5151/rollback', async (route) => {
    const body = JSON.parse(route.request.postData ?? '{}') as { dry_run?: boolean };
    await route.fulfill({ json: body.dry_run
      ? { dry_run: true, dns_restored: true, restore_to: { type: 'A', content: '10.1.1.1', ttl: 300, proxied: true }, checklist: ['DNS record restored to its previous value'] }
      : { status: 'rolled_back', dns_restored: true, checklist: ['DNS record restored to its previous value'] } });
  });

  await openBoard(browser, waveName);

  // Cutover: the preview shows the change; nothing is applied before the confirm box is ticked.
  await browser.locator(CARD(5151) + ' button:has-text("Cutover DNS")').click();
  await expect(browser.locator('#migDNS .mig-drawer')).toBeVisible();
  await browser.locator('#migDNS button:has-text("Dry run")').click();
  await expect(browser.locator('#migDNS .mig-sync-out')).toContainText('10.1.1.1');
  await expect(browser.locator('#migDNS .mig-sync-out')).toContainText('127.0.0.1');
  await expect(browser.locator('#migDNS #dn-run')).toBeDisabled();
  await browser.locator('#migDNS #dn-confirm').click();
  await browser.locator('#migDNS #dn-run').click();
  await expect(browser.locator('#migDNS .mig-sync-out')).toContainText('Done');

  // Rollback from the same board: the preview names the record it restores, then the restore runs after confirmation.
  await browser.locator('#migDNS button:has-text("Close")').click();
  await browser.locator(CARD(5151) + ' button:has-text("Rollback DNS")').click();
  await browser.locator('#migDNS #dn-reason').fill('health failed on the target');
  await browser.locator('#migDNS button:has-text("Dry run")').click();
  await expect(browser.locator('#migDNS .mig-sync-out')).toContainText('10.1.1.1');
  await browser.locator('#migDNS #dn-confirm').click();
  await browser.locator('#migDNS #dn-run').click();
  await expect(browser.locator('#migDNS .mig-sync-out')).toContainText('Done');

  await browser.unrouteAll();
  await browser.evaluate(async (wid: number) => { await fetch('/api/migration/waves/' + wid, { method: 'DELETE' }); }, waveId);
});
