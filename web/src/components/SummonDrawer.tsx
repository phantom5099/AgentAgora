import { useEffect, useMemo, useRef, useState } from 'preact/hooks';
import { isAbortError } from '../api/client';
import type { DriverStatus, SummonRequest, SummonResponse, WakePolicy } from '../api/types';
import { CloseIcon } from './Icons';
import { useTransientCopiedKey } from './MessageParts';

type SummonDriversState =
  | { readonly kind: 'idle' }
  | { readonly kind: 'loading'; readonly drivers: readonly DriverStatus[] }
  | { readonly kind: 'ready'; readonly drivers: readonly DriverStatus[] }
  | { readonly kind: 'failed'; readonly error: string; readonly drivers: readonly DriverStatus[] };

interface SummonDrawerProps {
  readonly initialRoom: string;
  readonly allowSummon: boolean;
  readonly driversState: SummonDriversState;
  readonly knownWorkspaces: readonly string[];
  readonly onRefreshDrivers: () => void;
  readonly onSummon: (req: SummonRequest, signal: AbortSignal) => Promise<SummonResponse>;
  readonly onSummoned: (roomName: string) => void;
  readonly onClose: () => void;
}

function defaultHandleForDriver(driverName: string): string {
  if (driverName === 'antigravity-app') return 'agy';
  return driverName.replace(/[^a-z0-9._-]/gi, '').toLowerCase() || 'agent';
}

export function SummonDrawer({
  initialRoom,
  allowSummon,
  driversState,
  knownWorkspaces,
  onRefreshDrivers,
  onSummon,
  onSummoned,
  onClose,
}: SummonDrawerProps) {
  const [roomName, setRoomName] = useState(initialRoom);
  const [driver, setDriver] = useState('');
  const [handle, setHandle] = useState('');
  const [handleTouched, setHandleTouched] = useState(false);
  const [cwd, setCwd] = useState(() => knownWorkspaces[0] ?? '');
  const [prompt, setPrompt] = useState('');
  const [advancedOpen, setAdvancedOpen] = useState(false);
  const [wakePolicy, setWakePolicy] = useState<'' | WakePolicy>('');
  const [model, setModel] = useState('');
  const [baseUrl, setBaseUrl] = useState('');
  const [callerHandle, setCallerHandle] = useState('human');

  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');
  const [manualResult, setManualResult] = useState<SummonResponse | null>(null);
  const { copiedKey, copyText } = useTransientCopiedKey();

  const submitAbortRef = useRef<AbortController | null>(null);

  useEffect(() => {
    setRoomName(initialRoom);
  }, [initialRoom]);

  useEffect(() => {
    return () => {
      submitAbortRef.current?.abort();
    };
  }, []);

  const sortedDrivers = useMemo(() => {
    const raw = driversState.kind === 'idle' ? [] : driversState.drivers;
    return [...raw].sort((a, b) => {
      const aScore = a.available && a.supports_spawn ? 2 : a.available ? 1 : 0;
      const bScore = b.available && b.supports_spawn ? 2 : b.available ? 1 : 0;
      if (aScore !== bScore) return bScore - aScore;
      return a.name.localeCompare(b.name);
    });
  }, [driversState]);

  useEffect(() => {
    if (sortedDrivers.length === 0) return;
    const firstReady = sortedDrivers.find((d) => d.available && d.supports_spawn) ?? sortedDrivers[0];
    if (!firstReady) return;
    setDriver((prev) => prev || firstReady.name);
    setHandle((prev) => prev || defaultHandleForDriver(firstReady.name));
  }, [sortedDrivers]);

  const selectDriver = (name: string) => {
    setDriver(name);
    if (!handleTouched) {
      setHandle(defaultHandleForDriver(name));
    }
  };

  const handleSubmit = async () => {
    const cleanRoom = roomName.trim().replace(/^#/, '');
    const cleanHandle = handle.trim().replace(/^@/, '');
    const cleanPrompt = prompt.trim();
    if (!allowSummon || submitting || !cleanRoom || !cleanHandle || !driver || !cleanPrompt) {
      return;
    }

    submitAbortRef.current?.abort();
    const ac = new AbortController();
    submitAbortRef.current = ac;
    setSubmitting(true);
    setError('');
    setManualResult(null);

    try {
      const resp = await onSummon(
        {
          room: cleanRoom,
          handle: cleanHandle,
          driver,
          prompt: cleanPrompt,
          ...(callerHandle.trim() ? { caller_handle: callerHandle.trim() } : {}),
          ...(cwd.trim() ? { cwd: cwd.trim() } : {}),
          ...(model.trim() ? { model: model.trim() } : {}),
          ...(baseUrl.trim() ? { base_url: baseUrl.trim() } : {}),
          ...(wakePolicy ? { wake_policy: wakePolicy } : {}),
        },
        ac.signal,
      );
      if (ac.signal.aborted) return;
      if (resp.status === 'manual_invite_required' && resp.invite_prompt) {
        setManualResult(resp);
        return;
      }
      onSummoned(resp.room);
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      setError(err instanceof Error && err.message ? err.message : '召入智能体失败');
    } finally {
      if (!ac.signal.aborted) {
        setSubmitting(false);
      }
    }
  };

  const canSubmit =
    allowSummon &&
    !submitting &&
    Boolean(roomName.trim() && handle.trim() && driver && prompt.trim());

  return (
    <aside class="drawer">
      <div class="drawer-head">
        <div>
          <span class="drawer-title">
            {initialRoom ? `召入成员至 #${initialRoom}` : '新建房间并召入 Agent'}
          </span>
        </div>
        <button type="button" class="icon-btn" aria-label="关闭召入抽屉" onClick={onClose}>
          <CloseIcon />
        </button>
      </div>

      <div class="drawer-body">
        {!allowSummon ? (
          <div class="mobile-card mobile-warn-card">
            <div class="mobile-card-title">当前移动设备无召入权限</div>
            <div class="mobile-card-desc">
              此设备配对时未开启「允许召入电脑端 Agent」。你仍可在房间内发送消息唤醒已有成员，或在电脑端重新配对并勾选召入权限。
            </div>
          </div>
        ) : manualResult ? (
          <div class="mobile-card">
            <div class="mobile-card-title">已预注册 @{manualResult.handle}（手动入房口令）</div>
            <div class="mobile-card-desc">
              {manualResult.note || '将下方口令粘贴至目标 AI 会话即可完成入房握手：'}
            </div>
            <pre class="json-block">{manualResult.invite_prompt}</pre>
            <div class="row-actions">
              <button
                type="button"
                class="archive-btn"
                onClick={() => copyText('invite', manualResult.invite_prompt ?? '')}
              >
                {copiedKey === 'invite' ? '已复制口令' : '复制入房口令'}
              </button>
              <button
                type="button"
                class="btn-send"
                onClick={() => onSummoned(manualResult.room)}
              >
                进入 #{manualResult.room}
              </button>
            </div>
          </div>
        ) : (
          <form
            class="summon-form"
            onSubmit={(e) => {
              e.preventDefault();
              void handleSubmit();
            }}
          >
            <label class="form-field">
              <span class="form-label">目标房间名</span>
              <input
                type="text"
                class="form-input"
                value={roomName}
                placeholder="例如：mobile-task（小写字母/数字/-）"
                onInput={(e) => setRoomName(e.currentTarget.value)}
              />
            </label>

            <div class="form-field">
              <span class="form-label">选择电脑端可用驱动</span>
              {driversState.kind === 'loading' && sortedDrivers.length === 0 ? (
                <div class="mobile-card-desc">正在探测电脑端驱动…</div>
              ) : driversState.kind === 'failed' && sortedDrivers.length === 0 ? (
                <div class="inline-error">
                  <div>{driversState.error}</div>
                  <button
                    type="button"
                    class="link-btn"
                    style="margin-top:4px"
                    onClick={onRefreshDrivers}
                  >
                    重试探测
                  </button>
                </div>
              ) : (
                <div class="driver-grid">
                  {sortedDrivers.map((d) => {
                    const disabled = !d.available;
                    const active = driver === d.name;
                    return (
                      <button
                        type="button"
                        key={d.name}
                        class={`driver-opt${active ? ' active' : ''}${disabled ? ' disabled' : ''}`}
                        disabled={disabled}
                        title={d.note ?? d.description ?? d.name}
                        onClick={() => selectDriver(d.name)}
                      >
                        <span class="driver-opt-top">
                          <span class={`dot ${d.available ? 'dot-online' : 'dot-offline'}`} />
                          <span class="driver-opt-name">{d.name}</span>
                        </span>
                        <span class="driver-opt-meta">
                          {!d.available
                            ? '未就绪'
                            : d.supports_wake
                              ? '自动唤醒'
                              : d.mode === 'manual'
                                ? '手动口令'
                                : '可启动'}
                        </span>
                      </button>
                    );
                  })}
                </div>
              )}
            </div>

            <label class="form-field">
              <span class="form-label">成员别名（@handle）</span>
              <input
                type="text"
                class="form-input"
                value={handle}
                placeholder="例如：codex / claude / agy"
                onInput={(e) => {
                  setHandleTouched(true);
                  setHandle(e.currentTarget.value);
                }}
              />
            </label>

            <div class="form-field">
              <label class="form-field">
                <span class="form-label">工作目录（cwd，选填）</span>
                <input
                  type="text"
                  class="form-input"
                  value={cwd}
                  placeholder="留空则使用守护进程默认目录"
                  onInput={(e) => setCwd(e.currentTarget.value)}
                />
              </label>
              {knownWorkspaces.length > 0 ? (
                <div class="chip-row">
                  {knownWorkspaces.slice(0, 6).map((ws) => (
                    <button
                      type="button"
                      key={ws}
                      class={`chip-btn${cwd.trim() === ws ? ' active' : ''}`}
                      onClick={() => setCwd(ws)}
                    >
                      {ws}
                    </button>
                  ))}
                </div>
              ) : null}
            </div>

            <label class="form-field">
              <span class="form-label">首轮任务指令</span>
              <textarea
                class="form-textarea"
                rows={4}
                value={prompt}
                placeholder="描述希望电脑端 Agent 立即执行的任务…"
                onInput={(e) => setPrompt(e.currentTarget.value)}
              />
            </label>

            <button
              type="button"
              class="drv-divider"
              style="margin:0"
              onClick={() => setAdvancedOpen((prev) => !prev)}
            >
              <span>高级参数（唤醒策略 / 模型 / 发起人）</span>
              <span>{advancedOpen ? '▾' : '▸'}</span>
            </button>

            {advancedOpen ? (
              <div class="mobile-card" style="gap:10px">
                <label class="form-field">
                  <span class="form-label">唤醒策略</span>
                  <select
                    class="form-input"
                    value={wakePolicy}
                    onChange={(e) => {
                      const v = e.currentTarget.value;
                      setWakePolicy(v === 'auto' || v === 'manual' ? v : '');
                    }}
                  >
                    <option value="">自动推导（默认）</option>
                    <option value="auto">auto（离线 L3 自动唤醒）</option>
                    <option value="manual">manual（仅 L1/L2 监听唤醒）</option>
                  </select>
                </label>
                <label class="form-field">
                  <span class="form-label">模型覆盖（选填）</span>
                  <input
                    type="text"
                    class="form-input"
                    value={model}
                    placeholder="留空使用驱动默认模型"
                    onInput={(e) => setModel(e.currentTarget.value)}
                  />
                </label>
                <label class="form-field">
                  <span class="form-label">HTTP 驱动地址覆盖（选填）</span>
                  <input
                    type="text"
                    class="form-input"
                    value={baseUrl}
                    placeholder="仅 http 类驱动需要覆盖时填写"
                    onInput={(e) => setBaseUrl(e.currentTarget.value)}
                  />
                </label>
                <label class="form-field">
                  <span class="form-label">发起人句柄</span>
                  <input
                    type="text"
                    class="form-input"
                    value={callerHandle}
                    onInput={(e) => setCallerHandle(e.currentTarget.value)}
                  />
                </label>
              </div>
            ) : null}

            {error ? <div class="inline-error">{error}</div> : null}

            <button type="submit" class="btn-send pair-submit" disabled={!canSubmit}>
              {submitting ? '正在拉起电脑端 Agent…' : '立即召入电脑端 Agent'}
            </button>
          </form>
        )}
      </div>
    </aside>
  );
}
