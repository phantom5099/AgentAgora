import { useEffect, useRef, useState } from 'preact/hooks';
import { isAbortError, redeemMobilePair, verifyMobileTOTP } from '../api/client';
import type { AuthMeResponse } from '../api/types';
import { BrandIcon, ShieldIcon } from './Icons';

type AuthMode = 'totp' | 'pair';

interface PairGateProps {
  readonly totpEnabled: boolean;
  readonly initialPairCode: string;
  readonly onAuthenticated: (auth: AuthMeResponse) => void;
}

function defaultDeviceLabel(): string {
  const ua = navigator.userAgent;
  if (/iPhone/i.test(ua)) return 'iPhone';
  if (/iPad/i.test(ua)) return 'iPad';
  if (/Android/i.test(ua)) return 'Android 手机';
  return '移动设备';
}

export function PairGate({ totpEnabled, initialPairCode, onAuthenticated }: PairGateProps) {
  const [mode, setMode] = useState<AuthMode>(() =>
    initialPairCode ? 'pair' : totpEnabled ? 'totp' : 'pair',
  );
  const [code, setCode] = useState(initialPairCode);
  const [label, setLabel] = useState(defaultDeviceLabel);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState('');

  const abortRef = useRef<AbortController | null>(null);
  const autoTriedRef = useRef(false);

  useEffect(() => {
    return () => {
      abortRef.current?.abort();
    };
  }, []);

  const submit = async (targetMode: AuthMode, rawCode: string, rawLabel: string) => {
    const trimmed = rawCode.trim();
    if (!trimmed || submitting) return;

    abortRef.current?.abort();
    const ac = new AbortController();
    abortRef.current = ac;
    setSubmitting(true);
    setError('');
    try {
      const payload = rawLabel.trim()
        ? { code: trimmed, label: rawLabel.trim() }
        : { code: trimmed };
      const resp =
        targetMode === 'totp'
          ? await verifyMobileTOTP(payload, ac.signal)
          : await redeemMobilePair(payload, ac.signal);
      if (ac.signal.aborted) return;
      onAuthenticated(resp);
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err)) return;
      setError(err instanceof Error && err.message ? err.message : '验证失败，请核对后重试');
    } finally {
      if (!ac.signal.aborted) {
        setSubmitting(false);
      }
    }
  };

  // Auto-redeem one-time ?pair= code immediately when opened via desktop QR scan.
  useEffect(() => {
    if (!initialPairCode || autoTriedRef.current) return;
    autoTriedRef.current = true;
    void submit('pair', initialPairCode, label);
  }, [initialPairCode]);

  const switchMode = (next: AuthMode) => {
    abortRef.current?.abort();
    setSubmitting(false);
    setMode(next);
    setCode('');
    setError('');
  };

  return (
    <div class="pair-shell">
      <div class="pair-card">
        <div class="pair-brand">
          <div class="brand-mark">
            <BrandIcon />
          </div>
          <div>
            <h1 class="pair-title">AgentAgora 移动端接入</h1>
            <div class="pair-sub">完成身份验证后即可实时查看房间并触发电脑端 Agent</div>
          </div>
        </div>

        {totpEnabled ? (
          <div class="pair-tabs" role="tablist">
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'totp'}
              class={`pair-tab${mode === 'totp' ? ' active' : ''}`}
              onClick={() => switchMode('totp')}
            >
              <ShieldIcon />
              <span>2FA 验证器</span>
            </button>
            <button
              type="button"
              role="tab"
              aria-selected={mode === 'pair'}
              class={`pair-tab${mode === 'pair' ? ' active' : ''}`}
              onClick={() => switchMode('pair')}
            >
              <span>一次性配对码</span>
            </button>
          </div>
        ) : null}

        <form
          class="pair-form"
          onSubmit={(e) => {
            e.preventDefault();
            void submit(mode, code, label);
          }}
        >
          <label class="form-field">
            <span class="form-label">
              {mode === 'totp' ? '6 位动态验证码' : '一次性配对码'}
            </span>
            <input
              type="text"
              class="form-input form-input-code"
              value={code}
              inputMode={mode === 'totp' ? 'numeric' : 'text'}
              autoComplete={mode === 'totp' ? 'one-time-code' : 'off'}
              autoCapitalize="characters"
              placeholder={mode === 'totp' ? '000000' : 'XXXXX-XXXXX'}
              maxLength={mode === 'totp' ? 8 : 16}
              autoFocus
              onInput={(e) => setCode(e.currentTarget.value)}
            />
          </label>

          <label class="form-field">
            <span class="form-label">设备名称（用于电脑端识别与吊销）</span>
            <input
              type="text"
              class="form-input"
              value={label}
              maxLength={48}
              placeholder="例如：我的手机"
              onInput={(e) => setLabel(e.currentTarget.value)}
            />
          </label>

          {error ? <div class="inline-error">{error}</div> : null}

          <button
            type="submit"
            class="btn-send pair-submit"
            disabled={submitting || !code.trim()}
          >
            {submitting ? '验证中…' : mode === 'totp' ? '验证并登录（30 天免输）' : '配对并登录'}
          </button>
        </form>

        <div class="pair-hint">
          {mode === 'totp'
            ? '请打开手机上的 2FA 验证器输入当前 6 位动态码；若尚未绑定验证器，请在电脑端打开「手机接入」生成一次性二维码。'
            : '请在电脑端打开「手机接入」或运行 agora mobile pair 获取 5 分钟有效的一次性配对码。'}
        </div>
      </div>
    </div>
  );
}
