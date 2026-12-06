import { mkdtemp, rm } from 'node:fs/promises';
import { createServer as createNetServer } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { spawn, execFileSync } from 'node:child_process';
import { DatabaseSync } from 'node:sqlite';

const binary = fileURLToPath(new URL('../../.browser/server', import.meta.url));

async function freePort() {
  return new Promise((resolve, reject) => {
    const probe = createNetServer();
    probe.unref();
    probe.on('error', reject);
    probe.listen(0, '127.0.0.1', () => {
      const { port } = probe.address();
      probe.close(() => resolve(port));
    });
  });
}

// Always own disposable data. Never reuse a running development/production server.
export async function startServer(port) {
  const listenPort = String(port ?? await freePort());
  const baseURL = `http://127.0.0.1:${listenPort}`;
  const dir = await mkdtemp(join(tmpdir(), 'ky-browser-'));
  const options = {
    cwd: dir,
    env: {
      PATH: process.env.PATH,
      KYPULSE_APP_URL: baseURL,
      KYPULSE_HOST: '127.0.0.1', KYPULSE_PORT: listenPort, KYPULSE_DB_DRIVER: 'sqlite',
      KYPULSE_DATA_DIR: join(dir, 'data'), KYPULSE_BACKUP_DIR: join(dir, 'backups'),
      KYPULSE_ADMIN_PASSWORD: 'BrowserInitial123!', KYPULSE_CAPTCHA_PROVIDER: 'none',
      KYPULSE_ALERT_ALLOW_HTTP: 'true', KYPULSE_KYYARD_ALLOW_HTTP: 'true',
      PUSH_RELAY_URL: '', APNS_RELAY_URL: '',
    },
    stdio: 'inherit',
  };
  // Bootstrap a real disposable viewer with the normal password hash, then lower its role
  // before the HTTP process starts. This database belongs only to this harness.
  try {
    execFileSync(binary, ['init-admin', '-username', 'admin', '-password', 'BrowserInitial123!'], options);
    execFileSync(binary, ['init-admin', '-username', 'viewer', '-password', 'BrowserViewer123!'], options);
    const fixtureDB = new DatabaseSync(join(dir, 'data', 'kypulse.db'));
    fixtureDB.prepare("UPDATE users SET role='viewer', must_change_password=0 WHERE username='viewer'").run();
    fixtureDB.close();
  } catch (error) {
    await rm(dir, { recursive: true, force: true });
    throw error;
  }

  const server = spawn(binary, [], options);
  const exited = new Promise((resolve, reject) => {
    server.on('error', reject);
    server.on('exit', code => resolve(code ?? 0));
  });

  const stop = async () => {
    if (server.exitCode === null && !server.killed) {
      server.kill('SIGTERM');
      const timer = setTimeout(() => { if (server.exitCode === null) server.kill('SIGKILL'); }, 10_000);
      timer.unref();
      try { await exited; } catch { /* already handled */ } finally { clearTimeout(timer); }
    }
    await rm(dir, { recursive: true, force: true });
  };

  // Wait until the server is serving HTTP.
  const deadline = Date.now() + 30_000;
  let ready = false;
  while (Date.now() < deadline) {
    if (server.exitCode !== null) break;
    try {
      const res = await fetch(`${baseURL}/healthz`);
      if (res.ok) { ready = true; break; }
    } catch { /* retry until listening */ }
    await new Promise(r => setTimeout(r, 100));
  }
  if (!ready) {
    await stop();
    throw new Error(`browser server on ${baseURL} did not become ready`);
  }
  return { baseURL, stop, server, exited };
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const srv = await startServer(process.env.KYPULSE_BROWSER_PORT || 5391);
  for (const signal of ['SIGTERM', 'SIGINT']) process.on(signal, () => srv.stop().then(() => process.exit(0)));
  const code = await srv.exited;
  await srv.stop();
  process.exit(code);
}
