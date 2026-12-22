import React, { useCallback, useEffect, useState } from 'react';
import { AppHeader } from './components/AppHeader';
import { AlertBar } from './components/AlertBar';
import { LicenseFooter } from './components/LicenseFooter';
import { PageBanner } from './components/PageHead';
import { Status } from './pages/Status';
import { Alerts } from './pages/Alerts';
import { Certificates } from './pages/Certificates';
import { Logs } from './pages/Logs';
import { Activity } from './pages/Activity';
import { AppDetail } from './pages/AppDetail';
import { Login } from './pages/Login';
import { ChangePassword } from './pages/ChangePassword';
import { Backup } from './pages/Backup';
import { Settings } from './pages/Settings';
import './styles/theme.css';
import './ky-ui/tokens.css';
import './ky-ui/navigation.css';
import './ky-ui/shell.css';
import './ky-ui/appearance.css';
import './ky-ui/appearance-themes.css';
import { secureFetch } from './api';
import { movedRoute, navigate, redirect, settingsSections, useHashRoute, type SettingsSection } from './router';
import { ApiError, getStatus, type StatusSummary } from './monitor';

// statusEvery is how often the alert bar re-reads /api/status.
const statusEvery = 15_000;

// The default service name keeps its old spelling (capsules are sealed under it); show the brand.
const brand = (name?: string) => (!name || name === 'kyPulse' ? 'KyPulse' : name);

export const App: React.FC = () => {
  const [user, setUser] = useState<any>(null);
  const [notice, setNotice] = useState('');
  const [loading, setLoading] = useState<boolean>(true);
  const [settings, setSettings] = useState<any>(null);
  const [status, setStatus] = useState<StatusSummary | null>(null);
  const [statusLoading, setStatusLoading] = useState(false);
  const route = useHashRoute();

  // A failed session lookup (503, or no answer) is not a sign-out: the sign-in form is only
  // for a real "authenticated: false", and nothing stored in the browser is cleared.
  const [unavailable, setUnavailable] = useState(false);
  // The busy retry button is aria-disabled, not disabled, so keyboard focus stays on it.
  const [retrying, setRetrying] = useState(false);
  const checkAuth = async (retry = false) => {
    if (retry) setRetrying(true);
    let down = false;
    try {
      const [authResp, setResp] = await Promise.all([fetch('/api/auth/me'), fetch('/api/settings').catch(() => null)]);
      if (setResp?.ok) setSettings(await setResp.json());
      // The server answers 503 when it cannot reach its database; a proxy may answer 502/504
      // or 429. Anything else (a 401 or 404 from a proxy) is not an outage: sign in.
      if (authResp.status >= 500 || authResp.status === 429) {
        down = true;
        return;
      }
      const a = authResp.ok ? await authResp.json() : { authenticated: false };
      if (a.authenticated) setUser(a.user);
    } catch (err) {
      console.error('Initialization error:', err);
      down = true;
    } finally {
      setUnavailable(down);
      setRetrying(false);
      setLoading(false);
    }
  };

  useEffect(() => {
    void checkAuth();
  }, []);

  // /api/settings returns more fields once authenticated, so re-read it after login.
  const loadSettings = async () => {
    const resp = await fetch('/api/settings');
    if (resp.ok) setSettings(await resp.json());
  };

  const refreshStatus = useCallback(async () => {
    setStatusLoading(true);
    try {
      setStatus(await getStatus());
    } catch (err) {
      // A 401 means the session ended: back to the login screen, no stale data behind it.
      if (err instanceof ApiError && err.status === 401) {
        setUser(null);
        setNotice('Signed out. Sign in again.');
      }
      setStatus(null);
    } finally {
      setStatusLoading(false);
    }
  }, []);

  const signedIn = !!user && !user.must_change_password;
  useEffect(() => {
    if (!signedIn) return;
    void refreshStatus();
    const timer = window.setInterval(() => void refreshStatus(), statusEvery);
    return () => window.clearInterval(timer);
  }, [signedIn, refreshStatus]);

  // Viewers deep-linking to an admin page land on Status; unknown paths do too.
  const isAdmin = user?.role === 'admin';
  useEffect(() => {
    if (!signedIn) return;
    const moved = movedRoute(route.path);
    if (moved) { redirect(moved); return; }
    const known = ['status', 'alerts', 'certificates', 'apps', 'settings', 'backup', 'logs', 'activity'];
    const head = route.parts[0] ?? 'status';
    const badSection = head === 'settings' && (route.parts.length !== 2 || !settingsSections.some((s) => s.id === route.parts[1]));
    if (!known.includes(head) || (['backup', 'logs', 'activity'].includes(head) && !isAdmin) || (head === 'apps' && route.parts.length !== 2) || badSection) redirect('/status');
  }, [signedIn, isAdmin, route]);

  useEffect(() => {
    const denied = () => { setUser(null); setStatus(null); setNotice('Session or administrator access ended. Sign in again.'); };
    window.addEventListener('logs-auth-denied', denied);
    return () => window.removeEventListener('logs-auth-denied', denied);
  }, []);

  const handleLogout = async () => {
    // Only a server answer ends the session: a proxy error page or a dropped connection
    // leaves the cookie in place, so say so instead of showing the sign-in screen. A 403 means
    // this browser lost its CSRF cookie: /api/auth/me issues it again, so ask once and retry;
    // if /me says signed out, it is done.
    const logout = () => secureFetch('/api/auth/logout', { method: 'POST' }).catch(() => null);
    const me = () => fetch('/api/auth/me').then((r) => (r.ok ? r.json() : null)).catch(() => null);
    let response = await logout();
    let signedOut = response?.ok === true;
    if (response?.status === 403) {
      const state = await me();
      if (state?.authenticated === true) response = await logout();
      signedOut = state?.authenticated === false || response?.ok === true;
    }
    // A 401 may come from something in front of the app: signed out only if /me says so.
    if (response?.status === 401) signedOut = (await me())?.authenticated === false;
    if (!signedOut) {
      setNotice('Sign-out did not reach the server, so this session may still be active. Try again.');
      return;
    }
    setNotice('');
    setUser(null);
    setStatus(null);
    navigate('/status');
  };

  if (loading) {
    return (
      <div style={{ minHeight: '100vh', display: 'flex', alignItems: 'center', justifyContent: 'center', background: 'var(--bg)', color: 'var(--ink)' }}>
        Loading {brand(settings?.app_name)}…
      </div>
    );
  }

  if (unavailable) {
    return (
      <main className="ky-auth">
        <div className="ky-auth-body">
          <div className="ky-auth-brand">
            <img className="ky-mark" src="/app-icon.png" width={56} height={56} alt="" />
            <h1>{brand(settings?.app_name)}</h1>
          </div>
          <div className="ky-auth-card" role="alert">
            <p>{brand(settings?.app_name)} is temporarily unavailable. You have not been signed out; try again in a moment.</p>
            <button type="button" className="ky-auth-submit" aria-disabled={retrying}
              onClick={() => { if (!retrying) void checkAuth(true); }}>
              {retrying ? 'Trying…' : 'Try again'}
            </button>
          </div>
        </div>
      </main>
    );
  }

  if (!user) {
    return (
      <>
      {notice && <p role="status" style={{ padding: 16 }}>{notice}</p>}
      <Login
        appName={brand(settings?.app_name)}
        ssoEnabled={settings?.sso_enabled === true}
        onSuccess={(u) => {
          setNotice('');
          setUser(u);
          void loadSettings();
        }}
      />
      </>
    );
  }

  if (user.must_change_password) {
    return <>{notice && <p role="alert" className="form-error" style={{ padding: 16 }}>{notice}</p>}<ChangePassword onLogout={handleLogout} onComplete={() => {
      setUser(null);
      setNotice('Password changed. Sign in with your new password.');
    }} /></>;
  }

  const head = route.parts[0] ?? 'status';
  return (
    <div className="ky-app">
      <AppHeader
        appName={brand(settings?.app_name)}
        activePath={route.path}
        user={user}
        onLogout={handleLogout}
        version={status?.version}
      />

      <main className="ky-content">
        {notice && <p role="alert" className="form-error" style={{ padding: 16 }}>{notice}</p>}
        <PageBanner.Provider value={<AlertBar status={status} loading={statusLoading} isAdmin={isAdmin} />}>
        {head === 'status' && <Status user={user} onChanged={refreshStatus} />}
        {head === 'alerts' && <Alerts user={user} />}
        {head === 'certificates' && <Certificates user={user} />}
        {head === 'apps' && route.parts[1] && <AppDetail key={`${route.parts[1]}:${user.id}:${user.role}`} id={route.parts[1]} user={user} onChanged={refreshStatus} />}
        {head === 'logs' && isAdmin && <Logs user={user} />}
        {head === 'activity' && isAdmin && <Activity user={user} />}
        {head === 'backup' && isAdmin && <Backup />}
        {head === 'settings' && settingsSections.some((s) => s.id === route.parts[1]) && (
          <Settings section={route.parts[1] as SettingsSection} settings={settings} user={user} onChanged={refreshStatus} onPasswordChanged={() => { setUser(null); setStatus(null); setNotice('Password changed. Sign in with your new password.'); }} />
        )}
        </PageBanner.Provider>
        <LicenseFooter className="ky-content-foot" appName={brand(settings?.app_name)} version={status?.version} />
      </main>
    </div>
  );
};
