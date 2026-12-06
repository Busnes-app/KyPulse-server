import { test as base, expect } from '@playwright/test';
import { startServer } from './server.mjs';
import { setupServer } from './setup.mjs';

export { expect };

// Each Playwright project binds a distinct worker-scoped serverKey so the four viewport/theme
// projects run in parallel against their own isolated disposable server and database.
export const test = base.extend({
  serverKey: ['', { option: true, scope: 'worker' }],
  serverURL: [async ({ serverKey: _ }, use) => {
    const srv = await startServer();
    try {
      await setupServer(srv.baseURL);
      await use(srv.baseURL);
    } finally {
      await srv.stop();
    }
  }, { scope: 'worker' }],
  baseURL: async ({ serverURL }, use) => {
    await use(serverURL);
  },
});
