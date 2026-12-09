import { useCallback, useEffect, useMemo, useRef, useState } from 'preact/hooks';
import {
  confirmMobileTOTP,
  createMobilePair,
  disableMobileTOTP,
  fetchMobileSessions,
  fetchMobileStatus,
  isAbortError,
  revokeAllMobileSessions,
  revokeMobileSession,
  setupMobileTOTP,
} from '../api/client';
import {
  assertNever,
  type MobileAuthMethod,
  type MobilePairResponse,
  type MobileSession,
  type MobileStatusResponse,
  type MobileTOTPSetupResponse,
} from '../api/types';
import { formatFullDateTime, formatRelativeTime } from '../logic/format';
import { encodeQrSvgPath } from '../logic/qr';
import { CloseIcon, ShieldIcon } from './Icons';
import { useTransientCopiedKey } from './MessageParts';

const SAVED_MOBILE_URL_KEY = 'agentagora.mobileBaseUrl';

type MobileLoadState =
  | { readonly kind: 'loading' }
  | {
      readonly kind: 'ready';
      readonly status: MobileStatusResponse;
      readonly sessions: readonly MobileSession[];
    }
  | { readonly kind: 'failed'; readonly error: string };

interface MobileDrawerProps {
  readonly onClose: () => void;
}

function loadSavedMobileURL(): string {
  try {
    return localStorage.getItem(SAVED_MOBILE_URL_KEY)?.trim() ?? '';
  } catch {
    return '';
  }
}

function saveMobileURL(url: string): void {
  try {
    const trimmed = url.trim();
    if (trimmed) localStorage.setItem(SAVED_MOBILE_URL_KEY, trimmed);
    else localStorage.removeItem(SAVED_MOBILE_URL_KEY);
  } catch {
    return;
  }
}

function authMethodLabel(method: MobileAuthMethod): string {
  switch (method) {
    case 'totp':
      return '2FA';
    case 'pair_code':
      return '配对码';
    case 'unknown':
      return '未知方式';
    default:
      return assertNever(method);
  }
}

function QrBox({ payload, label }: { readonly payload: string; readonly label: string }) {
  const qr = useMemo(() => encodeQrSvgPath(payload), [payload]);
  if (!qr) return null;
  return (
    <div class="qr-box">
      <svg
        class="qr-svg"
        viewBox={`0 0 ${qr.viewBoxSize} ${qr.viewBoxSize}`}
        role="img"
        aria-label={label}
        shape-rendering="crispEdges"
      >
        <rect width={qr.viewBoxSize} height={qr.viewBoxSize} fill="#FFFFFF" />
        <path d={qr.path} fill="#18181B" />
      </svg>
    </div>
  );
}

export function MobileDrawer({ onClose }: MobileDrawerProps) {
  const [loadState, setLoadState] = useState<MobileLoadState>({ kind: 'loading' });
  const [baseUrl, setBaseUrl] = useState(loadSavedMobileURL);
  const [deviceLabel, setDeviceLabel] = useState('我的手机');
  const [allowSummon, setAllowSummon] = useState(true);
  const [pairResult, setPairResult] = useState<MobilePairResponse | null>(null);
  const [pairBusy, setPairBusy] = useState(false);
  const [pairErr, setPairErr] = useState('');

  const [totpSetup, setTotpSetup] = useState<MobileTOTPSetupResponse | null>(null);
  const [totpCode, setTotpCode] = useState('');
  const [totpAllowSummon, setTotpAllowSummon] = useState(true);
  const [totpBusy, setTotpBusy] = useState(false);
  const [totpErr, setTotpErr] = useState('');
  const [confirmDisableTotp, setConfirmDisableTotp] = useState(false);

  const [sessionErr, setSessionErr] = useState('');
  const [revokingId, setRevokingId] = useState('');
  const { copiedKey, copyText } = useTransientCopiedKey();

  const loadAbortRef = useRef<AbortController | null>(null);
  const actionAbortsRef = useRef<Set<AbortController>>(new Set());
  const mountedRef = useRef(true);

  const refresh = useCallback(async () => {
    loadAbortRef.current?.abort();
    const ac = new AbortController();
    loadAbortRef.current = ac;
    setLoadState((prev) => (prev.kind === 'ready' ? prev : { kind: 'loading' }));
    try {
      const [status, sessResp] = await Promise.all([
        fetchMobileStatus(ac.signal),
        fetchMobileSessions(ac.signal),
      ]);
      if (ac.signal.aborted) return;
      setLoadState({ kind: 'ready', status, sessions: sessResp.sessions });
      setBaseUrl((prev) => {
        if (prev.trim()) return prev;
        const firstSuggested = status.suggested_urls[0];
        return firstSuggested ?? prev;
      });
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      setLoadState({
        kind: 'failed',
        error: err instanceof Error && err.message ? err.message : '加载移动端状态失败',
      });
    }
  }, []);

  useEffect(() => {
    mountedRef.current = true;
    void refresh();
    return () => {
      mountedRef.current = false;
      loadAbortRef.current?.abort();
      for (const ac of actionAbortsRef.current) ac.abort();
      actionAbortsRef.current.clear();
    };
  }, [refresh]);

  const trackAction = async <T,>(op: (signal: AbortSignal) => Promise<T>): Promise<T | null> => {
    const ac = new AbortController();
    actionAbortsRef.current.add(ac);
    try {
      return await op(ac.signal);
    } finally {
      actionAbortsRef.current.delete(ac);
    }
  };

  const handleCreatePair = async () => {
    if (pairBusy) return;
    setPairBusy(true);
    setPairErr('');
    try {
      const trimmedUrl = baseUrl.trim();
      saveMobileURL(trimmedUrl);
      const res = await trackAction((signal) =>
        createMobilePair(
          {
            label: deviceLabel.trim() || '我的手机',
            allow_summon: allowSummon,
            ...(trimmedUrl ? { base_url: trimmedUrl } : {}),
          },
          signal,
        ),
      );
      if (res && mountedRef.current) setPairResult(res);
    } catch (err) {
      if (!mountedRef.current || isAbortError(err)) return;
      setPairErr(err instanceof Error && err.message ? err.message : '生成配对码失败');
    } finally {
      if (mountedRef.current) setPairBusy(false);
    }
  };

  const handleStartTOTP = async () => {
    if (totpBusy) return;
    setTotpBusy(true);
    setTotpErr('');
    setConfirmDisableTotp(false);
    try {
      const res = await trackAction((signal) => setupMobileTOTP({}, signal));
      if (res && mountedRef.current) {
        setTotpSetup(res);
        setTotpCode('');
      }
    } catch (err) {
      if (!mountedRef.current || isAbortError(err)) return;
      setTotpErr(err instanceof Error && err.message ? err.message : '初始化 2FA 失败');
    } finally {
      if (mountedRef.current) setTotpBusy(false);
    }
  };

  const handleConfirmTOTP = async () => {
    if (totpBusy || !totpCode.trim()) return;
    setTotpBusy(true);
    setTotpErr('');
    try {
      const res = await trackAction((signal) =>
        confirmMobileTOTP({ code: totpCode.trim(), allow_summon: totpAllowSummon }, signal),
      );
      if (res && mountedRef.current) {
        setTotpSetup(null);
        setTotpCode('');
        await refresh();
      }
    } catch (err) {
      if (!mountedRef.current || isAbortError(err)) return;
      setTotpErr(err instanceof Error && err.message ? err.message : '动态码校验失败，请重试');
    } finally {
      if (mountedRef.current) setTotpBusy(false);
    }
  };

  const handleDisableTOTP = async () => {
    if (totpBusy) return;
    setTotpBusy(true);
    setTotpErr('');
    try {
      await trackAction((signal) => disableMobileTOTP(signal));
      if (!mountedRef.current) return;
      setConfirmDisableTotp(false);
      setTotpSetup(null);
      await refresh();
    } catch (err) {
      if (!mountedRef.current || isAbortError(err)) return;
      setTotpErr(err instanceof Error && err.message ? err.message : '停用 2FA 失败');
    } finally {
      if (mountedRef.current) setTotpBusy(false);
    }
  };

  const handleRevoke = async (id: string) => {
    if (revokingId) return;
    setRevokingId(id);
    setSessionErr('');
    try {
      await trackAction((signal) => revokeMobileSession(id, signal));
      if (mountedRef.current) await refresh();
    } catch (err) {
      if (!mountedRef.current || isAbortError(err)) return;
      setSessionErr(err instanceof Error && err.message ? err.message : '吊销设备失败');
    } finally {
      if (mountedRef.current) setRevokingId('');
    }
  };

  const handleRevokeAll = async () => {
    if (revokingId) return;
    setRevokingId('__all__');
    setSessionErr('');
    try {
      await trackAction((signal) => revokeAllMobileSessions(signal));
      if (mountedRef.current) await refresh();
    } catch (err) {
      if (!mountedRef.current || isAbortError(err)) return;
      setSessionErr(err instanceof Error && err.message ? err.message : '全部吊销失败');
    } finally {
      if (mountedRef.current) setRevokingId('');
    }
  };

  const status = loadState.kind === 'ready' ? loadState.status : null;
  const sessions = loadState.kind === 'ready' ? loadState.sessions : [];

  return (
    <aside class="drawer">
      <div class="drawer-head">
        <div>
          <span class="drawer-title">手机接入</span>
          {status ? (
            <span class="drawer-sub">
              {status.enabled ? status.listen_addr ?? '已开启' : '未监听端口'}
            </span>
          ) : null}
        </div>
        <button type="button" class="icon-btn" aria-label="关闭手机接入面板" onClick={onClose}>
          <CloseIcon />
        </button>
      </div>

      <div class="drawer-body">
        {loadState.kind === 'loading' ? (
          <div class="empty-rooms">正在加载移动端配置…</div>
        ) : loadState.kind === 'failed' ? (
          <div class="inline-error">
            <div>{loadState.error}</div>
            <button type="button" class="link-btn" style="margin-top:4px" onClick={() => void refresh()}>
              重试
            </button>
          </div>
        ) : status ? (
          <>
            {!status.enabled ? (
              <div class="mobile-card mobile-warn-card">
                <div class="mobile-card-title">独立移动端入口尚未开启</div>
                <div class="mobile-card-desc">
                  请以独立端口重启守护进程（与 4318 本机控制面物理隔离），按你的网络方式任选其一：
                </div>
                <div class="mobile-cmd-list">
                  <button
                    type="button"
                    class="mobile-cmd"
                    onClick={() => copyText('cmd-ts', 'agora serve --mobile-listen 127.0.0.1:4319')}
                  >
                    <code>Tailscale / 隧道：agora serve --mobile-listen 127.0.0.1:4319</code>
                    <span class="ref-copied">{copiedKey === 'cmd-ts' ? '已复制' : '复制'}</span>
                  </button>
                  <button
                    type="button"
                    class="mobile-cmd"
                    onClick={() => copyText('cmd-lan', 'agora serve --mobile-listen 0.0.0.0:4319')}
                  >
                    <code>同 Wi-Fi 局域网：agora serve --mobile-listen 0.0.0.0:4319</code>
                    <span class="ref-copied">{copiedKey === 'cmd-lan' ? '已复制' : '复制'}</span>
                  </button>
                </div>
              </div>
            ) : null}

            {/* Section 1: One-time QR Pairing */}
            <section class="mobile-card">
              <div class="mobile-card-title">一次性扫码配对</div>
              <div class="mobile-card-desc">
                配对码 5 分钟有效且仅可使用一次，扫码后浏览器自动换取 30 天 HttpOnly 会话。
              </div>

              <label class="form-field">
                <span class="form-label">手机访问地址（Tailscale HTTPS / 局域网 / 隧道域名）</span>
                <input
                  type="text"
                  class="form-input"
                  value={baseUrl}
                  placeholder="例如 https://my-pc.ts.net 或 http://192.168.1.10:4319"
                  onInput={(e) => setBaseUrl(e.currentTarget.value)}
                />
              </label>

              {status.suggested_urls.length > 0 ? (
                <div class="chip-row">
                  {status.suggested_urls.map((u) => (
                    <button
                      type="button"
                      key={u}
                      class={`chip-btn${baseUrl.trim() === u ? ' active' : ''}`}
                      onClick={() => setBaseUrl(u)}
                    >
                      {u}
                    </button>
                  ))}
                </div>
              ) : null}

              <label class="form-field">
                <span class="form-label">设备标签</span>
                <input
                  type="text"
                  class="form-input"
                  value={deviceLabel}
                  maxLength={48}
                  onInput={(e) => setDeviceLabel(e.currentTarget.value)}
                />
              </label>

              <label class="check-label">
                <input
                  type="checkbox"
                  checked={allowSummon}
                  onChange={(e) => setAllowSummon(e.currentTarget.checked)}
                />
                <span>允许此手机召入电脑端 Agent（room_summon）</span>
              </label>

              {pairErr ? <div class="inline-error">{pairErr}</div> : null}

              <button
                type="button"
                class="btn-send"
                disabled={pairBusy}
                onClick={() => void handleCreatePair()}
              >
                {pairBusy ? '生成中…' : pairResult ? '重新生成配对码' : '生成一次性配对码'}
              </button>

              {pairResult ? (
                <div class="pair-result">
                  {pairResult.pair_url ? (
                    <QrBox payload={pairResult.pair_url} label="手机扫码配对二维码" />
                  ) : null}
                  <div class="code-box">
                    <span class="code-box-val">{pairResult.code}</span>
                    <button
                      type="button"
                      class="link-btn"
                      onClick={() => copyText('pair-code', pairResult.code)}
                    >
                      {copiedKey === 'pair-code' ? '已复制' : '复制短码'}
                    </button>
                  </div>
                  {pairResult.pair_url ? (
                    <button
                      type="button"
                      class="link-btn"
                      onClick={() => copyText('pair-url', pairResult.pair_url ?? '')}
                    >
                      {copiedKey === 'pair-url' ? '已复制完整配对链接' : '复制完整扫码链接'}
                    </button>
                  ) : (
                    <div class="mobile-card-desc">
                      填入上方手机访问地址后重新生成，即可直接展示可扫描二维码。
                    </div>
                  )}
                  <div class="mobile-card-desc">
                    有效期至 {formatFullDateTime(pairResult.expires_at)}
                  </div>
                </div>
              ) : null}
            </section>

            {/* Section 2: 2FA TOTP Authenticator */}
            <section class="mobile-card">
              <div class="mobile-card-head">
                <span class="mobile-card-title">
                  <ShieldIcon />
                  <span>2FA 验证器（TOTP）</span>
                </span>
                <span class={`status-pill${status.totp_enabled ? ' on' : ''}`}>
                  {status.totp_enabled ? '已启用' : '未启用'}
                </span>
              </div>
              <div class="mobile-card-desc">
                绑定手机 2FA 验证器后，出门在外 Cookie 失效或更换设备时，直接输 6 位动态码即可自助登录，无需坐在电脑前。
              </div>

              {totpSetup ? (
                <div class="pair-result">
                  <QrBox payload={totpSetup.otpauth_uri} label="2FA 验证器绑定二维码" />
                  <div class="code-box">
                    <span class="code-box-val small">{totpSetup.secret}</span>
                    <button
                      type="button"
                      class="link-btn"
                      onClick={() => copyText('totp-sec', totpSetup.secret)}
                    >
                      {copiedKey === 'totp-sec' ? '已复制' : '复制密钥'}
                    </button>
                  </div>
                  <label class="check-label">
                    <input
                      type="checkbox"
                      checked={totpAllowSummon}
                      onChange={(e) => setTotpAllowSummon(e.currentTarget.checked)}
                    />
                    <span>允许 2FA 登录的设备召入电脑端 Agent</span>
                  </label>
                  <label class="form-field">
                    <span class="form-label">输入验证器当前 6 位动态码以激活</span>
                    <input
                      type="text"
                      class="form-input form-input-code"
                      value={totpCode}
                      inputMode="numeric"
                      maxLength={8}
                      placeholder="000000"
                      onInput={(e) => setTotpCode(e.currentTarget.value)}
                    />
                  </label>
                  {totpErr ? <div class="inline-error">{totpErr}</div> : null}
                  <div class="row-actions">
                    <button
                      type="button"
                      class="archive-btn"
                      disabled={totpBusy}
                      onClick={() => {
                        setTotpSetup(null);
                        setTotpErr('');
                      }}
                    >
                      取消
                    </button>
                    <button
                      type="button"
                      class="btn-send"
                      disabled={totpBusy || totpCode.trim().length < 6}
                      onClick={() => void handleConfirmTOTP()}
                    >
                      {totpBusy ? '验证中…' : '验证并启用 2FA'}
                    </button>
                  </div>
                </div>
              ) : status.totp_enabled ? (
                <>
                  <div class="mobile-meta-line">
                    账户：<code>{status.totp_account ?? 'owner'}</code> ·{' '}
                    {status.totp_allow_summon ? '允许召入 Agent' : '仅对话/查看'}
                  </div>
                  {totpErr ? <div class="inline-error">{totpErr}</div> : null}
                  {confirmDisableTotp ? (
                    <div class="row-actions">
                      <button
                        type="button"
                        class="archive-btn"
                        disabled={totpBusy}
                        onClick={() => setConfirmDisableTotp(false)}
                      >
                        取消
                      </button>
                      <button
                        type="button"
                        class="archive-btn danger"
                        disabled={totpBusy}
                        onClick={() => void handleDisableTOTP()}
                      >
                        {totpBusy ? '停用中…' : '确认停用 2FA'}
                      </button>
                    </div>
                  ) : (
                    <div class="row-actions">
                      <button
                        type="button"
                        class="archive-btn"
                        disabled={totpBusy}
                        onClick={() => void handleStartTOTP()}
                      >
                        重置密钥
                      </button>
                      <button
                        type="button"
                        class="archive-btn danger"
                        disabled={totpBusy}
                        onClick={() => setConfirmDisableTotp(true)}
                      >
                        停用 2FA
                      </button>
                    </div>
                  )}
                </>
              ) : (
                <>
                  {totpErr ? <div class="inline-error">{totpErr}</div> : null}
                  <button
                    type="button"
                    class="archive-btn"
                    disabled={totpBusy}
                    onClick={() => void handleStartTOTP()}
                  >
                    {totpBusy ? '生成密钥中…' : '绑定 2FA 验证器'}
                  </button>
                </>
              )}
            </section>

            {/* Section 3: Paired Devices */}
            <section class="mobile-card">
              <div class="mobile-card-head">
                <span class="mobile-card-title">已配对设备（{sessions.length}）</span>
                {sessions.length > 0 ? (
                  <button
                    type="button"
                    class="link-btn danger-link"
                    disabled={revokingId !== ''}
                    onClick={() => void handleRevokeAll()}
                  >
                    {revokingId === '__all__' ? '吊销中…' : '全部吊销'}
                  </button>
                ) : null}
              </div>

              {sessionErr ? <div class="inline-error">{sessionErr}</div> : null}

              {sessions.length === 0 ? (
                <div class="mobile-card-desc">暂无已登录移动设备</div>
              ) : (
                <div class="session-list">
                  {sessions.map((s) => (
                    <div class="session-row" key={s.id}>
                      <div class="session-info">
                        <div class="session-name">
                          <span>{s.label}</span>
                          <span class="session-tag">{authMethodLabel(s.auth_method)}</span>
                          <span class="session-tag">
                            {s.allow_summon ? '可召入' : '仅对话'}
                          </span>
                        </div>
                        <div class="session-sub">
                          活跃于 {formatRelativeTime(s.last_seen_at)} · ID <code>{s.id}</code>
                        </div>
                      </div>
                      <button
                        type="button"
                        class="archive-btn danger"
                        disabled={revokingId !== ''}
                        onClick={() => void handleRevoke(s.id)}
                      >
                        {revokingId === s.id ? '…' : '吊销'}
                      </button>
                    </div>
                  ))}
                </div>
              )}
            </section>
          </>
        ) : null}
      </div>
    </aside>
  );
}
