import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './browser',
  testMatch: '*.spec.mjs',
  // One worker per project; each worker owns its own disposable server via browser/fixture.mjs.
  workers: 4,
  forbidOnly: !!process.env.CI,
  retries: 0,
  timeout: 45000,
  use: { trace: 'retain-on-failure', screenshot: 'only-on-failure' },
  projects: ['light', 'dark'].flatMap(colorScheme => [390, 1280].map(width => ({
    name: `${colorScheme}-${width}`,
    use: {
      browserName: 'chromium',
      colorScheme,
      viewport: { width, height: 900 },
      serverKey: `${colorScheme}-${width}`,
    },
  }))),
});
