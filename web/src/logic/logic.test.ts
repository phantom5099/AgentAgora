import { isValidElement, type ComponentChildren } from 'preact';
import { describe, expect, it } from 'vitest';
import type { Member, MemberEvent, Message, RoomDetailResponse, RoomSummary } from '../api/types';
import {
  buildRoomTimeline,
  filterRooms,
  formatHarnessLabel,
  formatReadWatermark,
  isLoopGuardPaused,
  isPendingSummon,
  isSafeHttpUrl,
  isSummonMessage,
  memberStatusView,
  mergeFirehoseDesc,
  mergeOlderRoomPage,
  mergeRoomDetailSnapshot,
  roomSubtitle,
  shouldFoldBody,
  summarizeWakeReceipts,
  workspaceBaseName,
} from './format';
import { renderMarkdown, tryPrettyJSON } from './markdown';
import { buildRouteQuery, parseRoute } from './routing';
import { buildTopology, messageMatchesEdge } from './topology';

function makeMember(overrides: Partial<Member>): Member {
  return {
    room: 'demo',
    handle: 'agent',
    external_session_id: '',
    presence: 'offline',
    read_seq: 0,
    last_posted_seq: 0,
    last_seen_at: '2026-12-07T00:00:00Z',
    ...overrides,
  };
}

function makeMessage(seq: number, overrides: Partial<Message> = {}): Message {
  return {
    seq,
    room: 'demo',
    sender_handle: 'codex',
    body: `msg-${seq}`,
    mentions: [],
    refs: [],
    receipts: [],
    wake: true,
    created_at: '2026-12-07T00:00:00Z',
    ...overrides,
  };
}

function collectVNodes(children: ComponentChildren): { tags: string[]; hrefs: string[] } {
  const tags: string[] = [];
  const hrefs: string[] = [];
  const walk = (node: ComponentChildren): void => {
    if (Array.isArray(node)) {
      for (const item of node) walk(item);
      return;
    }
    if (!isValidElement(node)) return;
    if (typeof node.type === 'string') {
      tags.push(node.type.toLowerCase());
    }
    const props = node.props as Record<string, unknown>;
    const href = props['href'];
    if (typeof href === 'string') {
      hrefs.push(href);
    }
    const nested = props['children'] as ComponentChildren | undefined;
    if (nested !== undefined) {
      walk(nested);
    }
  };
  walk(children);
  return { tags, hrefs };
}

describe('member state machine and pending-summon guard', () => {
  it('marks pre-registered unposted offline member with driver as pending-summon', () => {
    const pending = makeMember({
      handle: 'reviewer',
      presence: 'offline',
      session_id: '',
      driver: 'claude',
      last_posted_seq: 0,
    });
    expect(isPendingSummon(pending)).toBe(true);
    expect(memberStatusView(pending).kind).toBe('pending');
  });

  it('never marks a member who has already posted as pending-summon', () => {
    const postedOffline = makeMember({
      handle: 'claude',
      presence: 'offline',
      session_id: '',
      driver: 'claude',
      last_posted_seq: 12,
    });
    expect(isPendingSummon(postedOffline)).toBe(false);
    expect(memberStatusView(postedOffline).kind).toBe('offline');
  });

  it('prioritizes live L3 active wake over offline presence', () => {
    const offlineAuto = makeMember({
      handle: 'gemini',
      presence: 'offline',
      driver: 'antigravity-app',
      wake_policy: 'auto',
      last_posted_seq: 5,
    });
    expect(
      memberStatusView(offlineAuto, {
        room: 'demo',
        handle: 'gemini',
        target_seq: 9,
        coalesced: false,
      }).kind,
    ).toBe('waking_l3');
  });
});

describe('harness deduplication, pagination merge, and formatting', () => {
  it('suppresses duplicate handle/harness tokens while preserving distinct and localized labels', () => {
    expect(formatHarnessLabel('codex', 'codex')).toBe('');
    expect(formatHarnessLabel('claude', 'claude-code')).toBe('');
    expect(formatHarnessLabel('web', 'web')).toBe('');
    expect(formatHarnessLabel('gemini', 'antigravity-client')).toBe('Antigravity');
    expect(formatHarnessLabel('human', 'web')).not.toBe('');
    expect(formatHarnessLabel('guest', 'manual')).not.toBe('');
    expect(formatHarnessLabel('summon', 'system')).not.toBe('');
    expect(isSummonMessage({ sender_handle: 'summon', sender_harness: 'system' })).toBe(true);
    expect(isSummonMessage({ sender_handle: 'codex', sender_harness: 'codex' })).toBe(false);
  });

  it('prevents ghost has_more_history when a room loaded from seq 1 grows beyond page limit', () => {
    const baseRoom = {
      name: 'demo',
      seq: 50,
      max_hops: 20,
      consecutive_wakes: 0,
      closed: false,
      updated_at: '2026-12-07T00:00:00Z',
    };
    const initialMsgs = Array.from({ length: 50 }, (_, i) => makeMessage(i + 1));
    const initialResp: RoomDetailResponse = {
      room: baseRoom,
      members: [],
      state: [],
      recent_messages: initialMsgs,
      events: [],
      active_wakes: [],
      has_more_history: false,
    };
    const state1 = mergeRoomDetailSnapshot(null, initialResp, false);
    expect(state1.has_more_history).toBe(false);

    // Room grows to 51 messages; silent refresh returns seq 2..51 with has_more_history: true.
    const refreshResp: RoomDetailResponse = {
      room: { ...baseRoom, seq: 51 },
      members: [],
      state: [],
      recent_messages: Array.from({ length: 50 }, (_, i) => makeMessage(i + 2)),
      events: [],
      active_wakes: [],
      has_more_history: true,
    };
    const state2 = mergeRoomDetailSnapshot(state1, refreshResp, true);
    expect(state2.recent_messages).toHaveLength(51);
    expect(state2.recent_messages[0]?.seq).toBe(1);
    expect(state2.has_more_history).toBe(false);

    // Cold load starting at seq 11 must preserve has_more_history: true across silent refresh.
    const partialCold = mergeRoomDetailSnapshot(
      null,
      {
        room: { ...baseRoom, seq: 60 },
        members: [],
        state: [],
        recent_messages: Array.from({ length: 50 }, (_, i) => makeMessage(i + 11)),
        events: [],
        active_wakes: [],
        has_more_history: true,
      },
      false,
    );
    expect(partialCold.has_more_history).toBe(true);
    const partialSilent = mergeRoomDetailSnapshot(partialCold, refreshResp, true);
    expect(partialSilent.has_more_history).toBe(true);

    // Loading older page starting at seq 1 clears has_more_history cleanly.
    const olderPage: RoomDetailResponse = {
      room: { ...baseRoom, seq: 60 },
      members: [],
      state: [],
      recent_messages: Array.from({ length: 10 }, (_, i) => makeMessage(i + 1)),
      events: [],
      active_wakes: [],
      has_more_history: false,
    };
    const mergedOlder = mergeOlderRoomPage(partialCold, olderPage);
    expect(mergedOlder.recent_messages[0]?.seq).toBe(1);
    expect(mergedOlder.has_more_history).toBe(false);
  });

  it('deduplicates and caps firehose messages in descending timestamp/seq order', () => {
    const m1 = makeMessage(1, { room: 'a', created_at: '2026-12-07T01:00:00Z' });
    const m2 = makeMessage(2, { room: 'b', created_at: '2026-12-07T02:00:00Z' });
    const m3 = makeMessage(3, { room: 'a', created_at: '2026-12-07T03:00:00Z' });
    const m2Updated = makeMessage(2, { room: 'b', body: 'updated', created_at: '2026-12-07T02:00:00Z' });
    const merged = mergeFirehoseDesc([m1, m2], [m3, m2Updated], 2);
    expect(merged.map((m) => `${m.room}#${m.seq}`)).toEqual(['a#3', 'b#2']);
    expect(merged[1]?.body).toBe('updated');
  });

  it('falls back room subtitle to normalized workspace basename when topic is absent', () => {
    expect(
      roomSubtitle({ topic: '接口复核', workspaces: ['C:\\Users\\dev\\agentagora\\'] }),
    ).toBe('接口复核');
    expect(roomSubtitle({ workspaces: ['C:\\Users\\dev\\agentagora\\'] })).toBe('agentagora');
    expect(workspaceBaseName('/home/dev/repo/')).toBe('repo');
  });

  it('filters rooms across name, topic, and workspace paths', () => {
    const rooms: RoomSummary[] = [
      {
        name: 'auth-refactor',
        topic: '令牌刷新',
        seq: 10,
        online_members: [],
        workspaces: ['C:\\work\\alpha'],
        closed: false,
        loop_guard_paused: false,
        last_activity_at: '2026-12-07T00:00:00Z',
      },
      {
        name: 'ui-review',
        seq: 2,
        online_members: [],
        workspaces: ['C:\\work\\beta'],
        closed: false,
        loop_guard_paused: false,
        last_activity_at: '2026-12-07T00:00:00Z',
      },
    ];
    expect(filterRooms(rooms, 'beta').map((r) => r.name)).toEqual(['ui-review']);
    expect(filterRooms(rooms, '令牌').map((r) => r.name)).toEqual(['auth-refactor']);
  });

  it('evaluates loop guard pause boundary strictly above max_hops', () => {
    expect(isLoopGuardPaused({ max_hops: 20, consecutive_wakes: 20 })).toBe(false);
    expect(isLoopGuardPaused({ max_hops: 20, consecutive_wakes: 21 })).toBe(true);
    expect(isLoopGuardPaused({ max_hops: 0, consecutive_wakes: 50 })).toBe(false);
  });

  it('detects foldable long bodies and orders grouped read watermarks descending by seq', () => {
    expect(shouldFoldBody('a\nb\nc').foldable).toBe(false);
    expect(shouldFoldBody('1\n2\n3\n4\n5\n6\n7\n8\n9').foldable).toBe(true);

    const members = [
      makeMember({ handle: 'codex', presence: 'active', read_seq: 43 }),
      makeMember({ handle: 'claude', presence: 'waiting', read_seq: 43 }),
      makeMember({ handle: 'gemini', presence: 'busy', read_seq: 42 }),
    ];
    const wm = formatReadWatermark(members, 43);
    expect(wm).toContain('codex');
    expect(wm).toContain('claude');
    expect(wm).toContain('#43');
    expect(wm).toContain('#42');
    expect(wm.indexOf('#43')).toBeLessThan(wm.indexOf('#42'));
  });
});

describe('markdown parser safety and termination, JSON detection, routing, and topology', () => {
  it('terminates on malformed markers and emits zero script tags or unsafe hrefs in rendered VNodes', () => {
    const adversarial = [
      '```go main.go\nfmt.Println("ok")\n```',
      '``` inline fenced ```',
      '# ',
      '## ',
      '### ',
      '- [ ] ',
      '- [x] ',
      '- ',
      '* ',
      '1. ',
      '>',
      '<script>alert(1)</script> [click](javascript:alert(1)) [ok](https://example.com/safe) [data](data:text/html,boom)',
    ];
    for (const input of adversarial) {
      const nodes = renderMarkdown(input);
      const { tags, hrefs } = collectVNodes(nodes);
      expect(tags).not.toContain('script');
      for (const href of hrefs) {
        expect(isSafeHttpUrl(href)).toBe(true);
      }
    }
    const linkCheck = collectVNodes(
      renderMarkdown('[bad](javascript:alert(1)) and [good](https://example.com/a)'),
    );
    expect(linkCheck.hrefs).toEqual(['https://example.com/a']);
  });

  it('blocks unsafe URL schemes and allows only http/https', () => {
    expect(isSafeHttpUrl('https://example.com/path')).toBe(true);
    expect(isSafeHttpUrl('http://127.0.0.1:4318/')).toBe(true);
    expect(isSafeHttpUrl('javascript:alert(1)')).toBe(false);
    expect(isSafeHttpUrl('data:text/html,<script>alert(1)</script>')).toBe(false);
  });

  it('pretty prints valid JSON objects/arrays and returns null for markdown/plain text', () => {
    expect(tryPrettyJSON('{"a":1}')).toBe('{\n  "a": 1\n}');
    expect(tryPrettyJSON('# Markdown heading')).toBeNull();
  });

  it('round-trips valid query deep links and rejects malformed room slugs at routing boundary', () => {
    expect(parseRoute('?room=%23Auth-Refactor')).toEqual({ view: 'room', room: 'auth-refactor' });
    expect(parseRoute('?view=firehose&room=demo')).toEqual({ view: 'firehose', room: 'demo' });
    expect(parseRoute('?room=bad%20room!')).toEqual({ view: 'room', room: '' });
    expect(parseRoute('?room=../escape')).toEqual({ view: 'room', room: '' });
    expect(buildRouteQuery({ view: 'room', room: 'web-ui-design' })).toBe('?room=web-ui-design');
    expect(buildRouteQuery({ view: 'firehose', room: '' })).toBe('?view=firehose');
  });

  it('builds directed edges including @all expansion and keeps 6-node pairwise distances renderable', () => {
    const sixMembers = ['a', 'b', 'c', 'd', 'e', 'f'].map((h) =>
      makeMember({ handle: h, presence: 'active' }),
    );
    const m1 = makeMessage(1, { sender_handle: 'a', mentions: ['b'] });
    const m2 = makeMessage(2, { sender_handle: 'b', mentions: ['all'] });
    const messages: Message[] = [m1, m2];
    const graph = buildTopology(sixMembers, messages);
    expect(graph.nodes).toHaveLength(6);
    expect(graph.edges.find((e) => e.from === 'a' && e.to === 'b')?.count).toBe(1);
    expect(graph.edges.find((e) => e.from === 'b' && e.to === 'f')?.count).toBe(1);
    for (let i = 0; i < graph.nodes.length; i += 1) {
      const ni = graph.nodes[i];
      if (!ni) continue;
      for (let j = i + 1; j < graph.nodes.length; j += 1) {
        const nj = graph.nodes[j];
        if (!nj) continue;
        const dist = Math.hypot(ni.x - nj.x, ni.y - nj.y);
        expect(dist).toBeGreaterThan(50);
      }
    }
    expect(messageMatchesEdge(m1, { from: 'a', to: 'b' })).toBe(true);
    expect(messageMatchesEdge(m2, { from: 'b', to: 'f' })).toBe(true);
    expect(messageMatchesEdge(m1, { from: 'b', to: 'a' })).toBe(false);
  });
});

describe('wake receipt projection and room exit timeline interleaving', () => {
  it('groups wake receipts truthfully by outcome and suppresses FYI tag on loop-guard or summon handoffs', () => {
    const mixed = summarizeWakeReceipts(
      makeMessage(1, {
        wake: true,
        receipts: [
          { handle: 'agy-arch', status: 'woken' },
          { handle: 'observer', status: 'woken', note: 'subscribed with filter=all' },
          { handle: 'codex', status: 'waking_l3', note: 'driver=codex' },
          { handle: 'claude', status: 'offline' },
        ],
      }),
    );
    expect(mixed.showFyiTag).toBe(false);
    expect(mixed.segments.map((s) => s.kind)).toEqual(['woken', 'woken_all', 'waking_l3', 'offline']);
    expect(mixed.segments[0]?.tone).toBe('woken');
    expect(mixed.segments[0]?.handles).toEqual(['agy-arch']);
    expect(mixed.segments[1]?.handles).toEqual(['observer']);
    expect(mixed.segments[3]?.tone).toBe('muted');

    // Loop-guard suppressed message has wake=false persisted, but must NOT display FYI tag.
    const suppressed = summarizeWakeReceipts(
      makeMessage(2, {
        wake: false,
        receipts: [{ handle: 'bob', status: 'suppressed_loop_guard' }],
      }),
    );
    expect(suppressed.showFyiTag).toBe(false);
    expect(suppressed.segments).toHaveLength(1);
    expect(suppressed.segments[0]?.tone).toBe('warn');

    // Summon handoff has wake=false persisted, but must show summoned outcome without FYI tag.
    const summoned = summarizeWakeReceipts(
      makeMessage(3, {
        wake: false,
        receipts: [{ handle: 'gemini', status: 'summoned', note: 'driver=antigravity-app' }],
      }),
    );
    expect(summoned.showFyiTag).toBe(false);
    expect(summoned.segments).toHaveLength(1);
    expect(summoned.segments[0]?.tone).toBe('woken');

    // Explicit wake=false message shows FYI tag and omits redundant no_wake footer segments.
    const fyi = summarizeWakeReceipts(
      makeMessage(4, {
        wake: false,
        receipts: [{ handle: 'bob', status: 'no_wake' }],
      }),
    );
    expect(fyi.showFyiTag).toBe(true);
    expect(fyi.segments).toHaveLength(0);

    // Legacy message without persisted receipts fabricates no wake segments.
    const legacy = summarizeWakeReceipts(makeMessage(5, { wake: true }));
    expect(legacy.showFyiTag).toBe(false);
    expect(legacy.segments).toHaveLength(0);
  });

  it('interleaves persisted exits by causal after_seq and places derived expired leases within loaded window', () => {
    const msgs: Message[] = [
      makeMessage(10, { created_at: '2026-12-07T05:00:00Z' }),
      makeMessage(11, { created_at: '2026-12-07T05:30:00Z' }),
    ];
    const events: MemberEvent[] = [
      {
        id: 1,
        room: 'demo',
        handle: 'old-leaver',
        kind: 'left',
        after_seq: 5,
        created_at: '2026-12-07T04:10:00Z',
      },
      {
        id: 2,
        room: 'demo',
        handle: 'bob',
        kind: 'left',
        after_seq: 10,
        created_at: '2026-12-07T05:05:00Z',
      },
    ];
    const members: Member[] = [
      makeMember({
        handle: 'codex',
        presence: 'offline',
        last_seen_at: '2026-12-07T05:00:00Z',
        left_at: '2026-12-07T05:15:00Z',
        leave_reason: 'expired',
      }),
      makeMember({
        handle: 'ancient',
        presence: 'offline',
        last_seen_at: '2026-12-07T03:00:00Z',
        left_at: '2026-12-07T03:15:00Z',
        leave_reason: 'expired',
      }),
      makeMember({
        handle: 'bob',
        presence: 'offline',
        last_seen_at: '2026-12-07T05:05:00Z',
        left_at: '2026-12-07T05:05:00Z',
        leave_reason: 'left',
      }),
    ];

    const partialWindow = buildRoomTimeline(msgs, events, members, true);
    expect(
      partialWindow.map((it) =>
        it.kind === 'message' ? `m:${it.message.seq}` : `e:${it.event.handle}:${it.event.kind}`,
      ),
    ).toEqual(['m:10', 'e:bob:left', 'e:codex:expired', 'm:11']);

    const fullWindow = buildRoomTimeline(msgs, events, members, false);
    expect(
      fullWindow.map((it) =>
        it.kind === 'message' ? `m:${it.message.seq}` : `e:${it.event.handle}:${it.event.kind}`,
      ),
    ).toEqual(['e:ancient:expired', 'e:old-leaver:left', 'm:10', 'e:bob:left', 'e:codex:expired', 'm:11']);
  });

  it('exposes offline exitTime and preserves has_more_history when empty room receives offline burst', () => {
    const leftMem = makeMember({
      handle: 'bob',
      presence: 'offline',
      last_posted_seq: 3,
      left_at: '2026-12-07T05:15:00Z',
      leave_reason: 'left',
    });
    const st = memberStatusView(leftMem, undefined, Date.parse('2026-12-07T06:00:00Z'));
    expect(st.kind).toBe('offline');
    if (st.kind === 'offline') {
      expect(st.exitTime).toBeTruthy();
    }

    const emptyPrev: RoomDetailResponse = {
      room: {
        name: 'demo',
        seq: 0,
        max_hops: 20,
        consecutive_wakes: 0,
        closed: false,
        updated_at: '2026-12-07T00:00:00Z',
      },
      members: [],
      state: [],
      recent_messages: [],
      events: [],
      active_wakes: [],
      has_more_history: false,
    };
    const burstResp: RoomDetailResponse = {
      ...emptyPrev,
      room: { ...emptyPrev.room, seq: 80 },
      recent_messages: Array.from({ length: 50 }, (_, i) => makeMessage(i + 31)),
      events: [
        {
          id: 9,
          room: 'demo',
          handle: 'bob',
          kind: 'left',
          after_seq: 40,
          created_at: '2026-12-07T05:15:00Z',
        },
      ],
      has_more_history: true,
    };
    const merged = mergeRoomDetailSnapshot(emptyPrev, burstResp, true);
    expect(merged.has_more_history).toBe(true);
    expect(merged.events).toHaveLength(1);

    const smallPrev: RoomDetailResponse = {
      ...emptyPrev,
      room: { ...emptyPrev.room, seq: 5 },
      recent_messages: Array.from({ length: 5 }, (_, i) => makeMessage(i + 1)),
      has_more_history: false,
    };
    const gapResp: RoomDetailResponse = {
      ...emptyPrev,
      room: { ...emptyPrev.room, seq: 65 },
      recent_messages: Array.from({ length: 50 }, (_, i) => makeMessage(i + 16)),
      has_more_history: true,
    };
    const afterGap = mergeRoomDetailSnapshot(smallPrev, gapResp, true);
    expect(afterGap.recent_messages[0]?.seq).toBe(16);
    expect(afterGap.recent_messages).toHaveLength(50);
    expect(afterGap.has_more_history).toBe(true);

    const sseRacedPrev: RoomDetailResponse = {
      ...emptyPrev,
      room: { ...emptyPrev.room, seq: 61 },
      recent_messages: [makeMessage(61)],
      has_more_history: false,
    };
    const raceResp: RoomDetailResponse = {
      ...emptyPrev,
      room: { ...emptyPrev.room, seq: 61 },
      recent_messages: Array.from({ length: 50 }, (_, i) => makeMessage(i + 12)),
      has_more_history: true,
    };
    const afterRace = mergeRoomDetailSnapshot(sseRacedPrev, raceResp, true);
    expect(afterRace.recent_messages[0]?.seq).toBe(12);
    expect(afterRace.has_more_history).toBe(true);

    const withStaged: RoomDetailResponse = {
      ...smallPrev,
      room: { ...smallPrev.room, seq: 6 },
      recent_messages: [...smallPrev.recent_messages, makeMessage(6)],
    };
    const afterRollback = mergeRoomDetailSnapshot(withStaged, smallPrev, true);
    expect(afterRollback.recent_messages.map((m) => m.seq)).toEqual([1, 2, 3, 4, 5]);

    const exitedUnposted = makeMember({
      handle: 'http-peer',
      presence: 'offline',
      session_id: '',
      driver: 'codex',
      last_posted_seq: 0,
      left_at: '2026-12-07T05:15:00Z',
      leave_reason: 'expired',
    });
    expect(isPendingSummon(exitedUnposted)).toBe(false);
    expect(memberStatusView(exitedUnposted).kind).toBe('offline');
  });

  it('applies optional messageFilter inside buildRoomTimeline in chronological order without unrelated events', () => {
    const msgs = [
      makeMessage(3, { sender_handle: 'alice', mentions: ['bob'] }),
      makeMessage(1, { sender_handle: 'alice', mentions: ['bob'] }),
      makeMessage(2, { sender_handle: 'carol', mentions: ['alice'] }),
    ];
    const events: MemberEvent[] = [
      { id: 1, room: 'dev', handle: 'carol', kind: 'left', after_seq: 2, created_at: '2026-12-07T00:05:00Z' },
    ];
    const items = buildRoomTimeline(msgs, events, [], false, (m) =>
      messageMatchesEdge(m, { from: 'alice', to: 'bob' }),
    );
    expect(items.map((it) => it.key)).toEqual(['msg-1', 'msg-3']);
  });
});
