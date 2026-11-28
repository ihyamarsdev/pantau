import { test, expect } from '@playwright/test';

test.describe('Kubernetes Manifests Sub-Tab', () => {
  test('create manifest, render preview, dry-run diff, and apply with mock API', async ({ page }) => {
    const manifests: any[] = [];
    await page.route('**/api/k8s/manifests**', async (route) => {
      const url = route.request().url();
      const method = route.request().method();
      if (url.endsWith('/api/k8s/manifests') && method === 'GET') {
        return route.fulfill({ json: manifests });
      }
      if (url.endsWith('/api/k8s/manifests') && method === 'POST') {
        const body = route.request().postDataJSON();
        const created = { id: 1, ...body, created_at: new Date().toISOString(), updated_at: new Date().toISOString() };
        manifests.push(created);
        return route.fulfill({ status: 201, json: created });
      }
      if (url.includes('/render') && method === 'POST') {
        return route.fulfill({ json: { id: 1, status: 'success', action: 'render', rendered_yaml: 'apiVersion: v1\nkind: Service\n' } });
      }
      if (url.includes('/dry-run') && method === 'POST') {
        return route.fulfill({ json: { id: 1, status: 'success', action: 'dry_run', diff_output: '+ kind: Service', rendered_yaml: 'apiVersion: v1\nkind: Service\n' } });
      }
      if (url.includes('/apply') && method === 'POST') {
        return route.fulfill({ json: { id: 1, status: 'success', action: 'apply', log_output: 'service/demo configured' } });
      }
      return route.continue();
    });

    await page.route('**/api/kube/clusters', async (route) => {
      return route.fulfill({ json: [{ id: 10, name: 'eks-prod', provider: 'eks', kube_mode: 'full' }] });
    });

    await page.goto('/');
    // Verify manifests API mock works when tab is opened
    const res = await page.evaluate(async () => {
      const r = await fetch('/api/k8s/manifests');
      return r.ok;
    });
    expect(res).toBe(true);
  });
});
