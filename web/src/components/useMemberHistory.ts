import { useCallback, useEffect, useRef, useState } from 'preact/hooks';
import { fetchMemberMessages, isAbortError } from '../api/client';
import type { MemberMessagesResponse, Message } from '../api/types';
import { mergeMemberHistory, mergeMessagesAsc } from '../logic/format';

interface MemberHistory extends MemberMessagesResponse {
  readonly room: string;
  readonly sender: string;
  readonly loading: boolean;
  readonly error: string;
  readonly beforeSeq: number | undefined;
}

export function useMemberHistory(handleAuthError: (err: unknown) => boolean) {
  const [history, setHistory] = useState<MemberHistory | null>(null);
  const current = useRef(history);
  current.current = history;
  const request = useRef<AbortController | null>(null);

  const close = useCallback(() => {
    request.current?.abort();
    setHistory(null);
  }, []);
  useEffect(() => () => request.current?.abort(), []);

  const load = useCallback(async (room: string, sender: string, beforeSeq?: number) => {
    request.current?.abort();
    const ac = new AbortController();
    request.current = ac;
    const prev = current.current;
    const base = prev?.room === room && prev.sender === sender
      ? prev
      : { messages: [], has_more_history: false };
    setHistory({ room, sender, ...base, loading: true, error: '', beforeSeq });
    try {
      const page = await fetchMemberMessages(room, sender, {
        limit: 50,
        ...(beforeSeq !== undefined ? { beforeSeq } : {}),
      }, ac.signal);
      if (ac.signal.aborted) return false;
      setHistory((h) => {
        if (!h || h.room !== room || h.sender !== sender) return h;
        if (beforeSeq !== undefined) {
          return { ...h, ...page, messages: mergeMessagesAsc(page.messages, h.messages), loading: false };
        }
        const latest = mergeMemberHistory(base, page);
        // Keep SSE messages that arrived while the initial load or refresh was in flight.
        const lastSeq = base.messages[base.messages.length - 1]?.seq ?? 0;
        const live = h.messages.filter((m) => m.seq > lastSeq);
        return { ...h, ...latest, messages: mergeMessagesAsc(live, latest.messages), loading: false };
      });
      return true;
    } catch (err) {
      if (ac.signal.aborted || isAbortError(err) || handleAuthError(err)) return false;
      const error = err instanceof Error ? err.message : '加载成员聊天记录失败';
      setHistory((h) => h && { ...h, loading: false, error });
      return false;
    }
  }, [handleAuthError]);

  const refresh = useCallback(() => {
    const h = current.current;
    if (h) void load(h.room, h.sender);
  }, [load]);

  const receive = useCallback((msg: Message) => {
    setHistory((h) => h && h.room === msg.room && h.sender === msg.sender_handle
      ? { ...h, messages: mergeMessagesAsc(h.messages, [msg]) }
      : h);
  }, []);

  const loadMore = async () => {
    const oldest = history?.messages[0];
    if (!history || history.loading || !history.has_more_history || !oldest) return false;
    return load(history.room, history.sender, oldest.seq);
  };

  return { history, open: load, close, refresh, receive, loadMore };
}
