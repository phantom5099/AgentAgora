import { useCallback, useEffect, useRef, useState } from 'preact/hooks';
import type { Ref } from '../api/types';
import { isSafeHttpUrl, type WakeBadge, type WakeSummarySegment } from '../logic/format';
import { BoltIcon, CommitIcon, FileIcon, LinkIcon } from './Icons';

/**
 * Manages a transient "copied" key with automatic timer cleanup on repeat clicks and unmount.
 */
export function useTransientCopiedKey(durationMs = 1500) {
  const [copiedKey, setCopiedKey] = useState('');
  const timerRef = useRef<number | null>(null);
  const mountedRef = useRef(true);

  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
        timerRef.current = null;
      }
    };
  }, []);

  const markCopied = useCallback(
    (key: string) => {
      if (!mountedRef.current) return;
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
      setCopiedKey(key);
      timerRef.current = window.setTimeout(() => {
        timerRef.current = null;
        if (mountedRef.current) {
          setCopiedKey((cur) => (cur === key ? '' : cur));
        }
      }, durationMs);
    },
    [durationMs],
  );

  const copyFallback = useCallback((text: string): boolean => {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', 'true');
    ta.style.position = 'fixed';
    ta.style.top = '0';
    ta.style.left = '0';
    ta.style.opacity = '0';
    ta.style.pointerEvents = 'none';
    document.body.appendChild(ta);
    try {
      ta.focus();
      ta.select();
      ta.setSelectionRange(0, text.length);
      return document.execCommand('copy');
    } catch {
      return false;
    } finally {
      document.body.removeChild(ta);
    }
  }, []);

  const copyText = useCallback(
    (key: string, text: string) => {
      if (navigator.clipboard && window.isSecureContext) {
        void navigator.clipboard
          .writeText(text)
          .then(() => markCopied(key))
          .catch(() => {
            if (copyFallback(text)) markCopied(key);
          });
        return;
      }
      if (copyFallback(text)) {
        markCopied(key);
      }
    },
    [copyFallback, markCopied],
  );

  return { copiedKey, copyText };
}

function refIcon(kind: string) {
  const k = kind.toLowerCase();
  if (k === 'commit' || k === 'pr') return <CommitIcon />;
  if (k === 'url' || k === 'link') return <LinkIcon />;
  return <FileIcon />;
}

interface RefStripProps {
  readonly refItem: Ref;
  readonly copied?: boolean;
  readonly onCopy?: (target: string) => void;
}

export function RefStrip({ refItem, copied = false, onCopy }: RefStripProps) {
  const isUrl =
    (refItem.kind.toLowerCase() === 'url' || refItem.kind.toLowerCase() === 'link') &&
    isSafeHttpUrl(refItem.target);

  if (isUrl) {
    return (
      <a class="ref-strip" href={refItem.target} target="_blank" rel="noopener noreferrer">
        {refIcon(refItem.kind)}
        <span class="ref-path">{refItem.target}</span>
        {refItem.note ? <span class="ref-note">{refItem.note}</span> : null}
      </a>
    );
  }

  if (onCopy) {
    return (
      <button
        type="button"
        class="ref-strip"
        title="点击复制路径"
        onClick={() => onCopy(refItem.target)}
      >
        {refIcon(refItem.kind)}
        <span class="ref-path">{refItem.target}</span>
        {refItem.note ? <span class="ref-note">{refItem.note}</span> : null}
        {copied ? <span class="ref-copied">已复制</span> : null}
      </button>
    );
  }

  return (
    <span class="ref-strip">
      {refIcon(refItem.kind)}
      <span class="ref-path">{refItem.target}</span>
      {refItem.note ? <span class="ref-note">{refItem.note}</span> : null}
    </span>
  );
}

interface WakeBadgeTagProps {
  readonly badge: WakeBadge;
}

export function WakeBadgeTag({ badge }: WakeBadgeTagProps) {
  return (
    <span class={`wake-badge wake-badge-${badge.tone}`} title={badge.title}>
      {badge.kind === 'wake' ? <BoltIcon /> : null}
      <span>{badge.label}</span>
    </span>
  );
}

interface WakeReceiptsBarProps {
  readonly segments: readonly WakeSummarySegment[];
}

export function WakeReceiptsBar({ segments }: WakeReceiptsBarProps) {
  if (segments.length === 0) return null;
  return (
    <div class="wake-strip">
      {segments.map((seg, idx) => (
        <span key={`${seg.kind}-${idx}`} class={`wake-seg wake-${seg.tone}`} title={seg.title}>
          {idx > 0 ? <span class="wake-sep">·</span> : null}
          {seg.tone === 'woken' && idx === 0 ? <BoltIcon /> : null}
          <span>{seg.text}</span>
        </span>
      ))}
    </div>
  );
}
