import { isValidElement, type ComponentChildren } from 'preact';
import { describe, expect, it } from 'vitest';
import type {
  Member,
  MemberEvent,
  Message,
  RoomDetailResponse,
  RoomSummary,
  StateMeta,
} from '../api/types';
import {
  reconcileBlackboardCache,
  stateRevisionKey,
  type LoadedEntryState,
} from './blackboard';
import {
  buildRoomTimeline,
  filterRooms,
  formatByteSize,
  formatHarnessLabel,
  formatReadWatermark,
  formatStateMetrics,
  isLoopGuardPaused,
  isPendingSummon,
  isSafeHttpUrl,
  isSummonMessage,
  memberStatusView,
  memberWakePolicyView,
  mergeFirehoseDesc,
  mergeMemberHistory,
  mergeOlderRoomPage,
  mergeRoomDetailSnapshot,
  roomSubtitle,
  shouldFoldBody,
  summarizeMembersWake,
  summarizeWakeReceipts,
  workspaceBaseName,
} from './format';
import { renderMarkdown, tryPrettyJSON } from './markdown';
import { encodeQrMatrix, encodeQrSvgPath } from './qr';
import { buildRouteQuery, extractPairCodeFromSearch, parseRoute } from './routing';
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

  it('classifies member wake policy readiness and summarizes room wake counts', () => {
    const ready = makeMember({
      handle: 'lead',
      harness: 'antigravity-client',
      driver: 'antigravity-app',
      wake_policy: 'auto',
      external_session_id: 'conv-1',
      presence: 'waiting',
    });
    const noSession = makeMember({
      handle: 'worker-a',
      driver: 'codex',
      wake_policy: 'auto',
      external_session_id: '',
      presence: 'active',
    });
    const noDriver = makeMember({
      handle: 'worker-b',
      wake_policy: 'auto',
      external_session_id: '',
      presence: 'active',
    });
    const manualDriverAuto = makeMember({
      handle: 'worker-c',
      driver: 'manual',
      wake_policy: 'auto',
      presence: 'offline',
    });
    const boundManual = makeMember({
      handle: 'worker-d',
      driver: 'claude',
      wake_policy: 'manual',
      presence: 'offline',
    });
    const plainManual = makeMember({
      handle: 'worker-e',
      harness: 'antigravity-client',
      presence: 'active',
    });
    const webHuman = makeMember({
      handle: 'human',
      harness: 'web',
      presence: 'active',
    });

    const readyView = memberWakePolicyView(ready);
    expect(readyView).toMatchObject({ kind: 'l3_ready', shortLabel: 'auto', showInRow: true, driverMissing: false, sessionMissing: false });

    const noSessionView = memberWakePolicyView(noSession);
    expect(noSessionView).toMatchObject({ kind: 'auto_incomplete', shortLabel: 'auto!', driverMissing: false, sessionMissing: true });
    expect(noSessionView.detailLabel).toContain('外部会话 ID');

    const noDriverView = memberWakePolicyView(noDriver);
    expect(noDriverView).toMatchObject({ kind: 'auto_incomplete', driverMissing: true, sessionMissing: true });
    expect(noDriverView.detailLabel).toContain('驱动');

    const manualDriverAutoView = memberWakePolicyView(manualDriverAuto);
    expect(manualDriverAutoView).toMatchObject({ kind: 'auto_incomplete', driverMissing: true, sessionMissing: false });

    expect(memberWakePolicyView(boundManual)).toMatchObject({ kind: 'manual_bound', shortLabel: 'manual', showInRow: true });
    expect(memberWakePolicyView(plainManual)).toMatchObject({ kind: 'manual', shortLabel: 'manual', showInRow: true });
    expect(memberWakePolicyView(webHuman)).toMatchObject({ kind: 'manual', showInRow: false });

    expect(
      summarizeMembersWake([ready, noSession, noDriver, manualDriverAuto, boundManual, plainManual, webHuman]),
    ).toEqual({ l3Ready: 1, autoIncomplete: 3, waiting: 1, online: 5, total: 7 });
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
    expect(isLoopGuardPaused({ max_hops: 50, consecutive_wakes: 50 })).toBe(false);
    expect(isLoopGuardPaused({ max_hops: 50, consecutive_wakes: 51 })).toBe(true);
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
    expect(mixed.wakeBadge.kind).toBe('wake');
    expect(mixed.muteMentions).toBe(false);
    expect(mixed.segments.map((s) => s.kind)).toEqual(['woken', 'woken_all', 'waking_l3', 'offline']);
    expect(mixed.segments[0]?.tone).toBe('woken');
    expect(mixed.segments[0]?.handles).toEqual(['agy-arch']);
    expect(mixed.segments[1]?.handles).toEqual(['observer']);
    expect(mixed.segments[3]?.tone).toBe('muted');

    // Loop-guard suppressed message has wake=false persisted, but must display suppressed badge.
    const suppressed = summarizeWakeReceipts(
      makeMessage(2, {
        wake: false,
        receipts: [{ handle: 'bob', status: 'suppressed_loop_guard' }],
      }),
    );
    expect(suppressed.wakeBadge.kind).toBe('suppressed');
    expect(suppressed.muteMentions).toBe(false);
    expect(suppressed.segments).toHaveLength(1);
    expect(suppressed.segments[0]?.tone).toBe('warn');

    // Summon handoff has wake=false persisted, but must show summoned badge without muting mentions.
    const summoned = summarizeWakeReceipts(
      makeMessage(3, {
        wake: false,
        receipts: [{ handle: 'gemini', status: 'summoned', note: 'driver=antigravity-app' }],
      }),
    );
    expect(summoned.wakeBadge.kind).toBe('summon');
    expect(summoned.muteMentions).toBe(false);
    expect(summoned.segments).toHaveLength(1);
    expect(summoned.segments[0]?.tone).toBe('woken');

    // Explicit wake=false message shows no_wake badge, mutes mentions, and omits redundant footer segments.
    const fyi = summarizeWakeReceipts(
      makeMessage(4, {
        wake: false,
        mentions: ['bob', 'carol'],
        receipts: [
          { handle: 'bob', status: 'no_wake' },
          { handle: 'carol', status: 'no_wake' },
        ],
      }),
    );
    expect(fyi.wakeBadge.kind).toBe('no_wake');
    expect(fyi.wakeBadge.title).toContain('2');
    expect(fyi.muteMentions).toBe(true);
    expect(fyi.segments).toHaveLength(0);

    // Wake=true message without mentions or receipts surfaces wake_no_mentions without fabricating segments.
    const noMentions = summarizeWakeReceipts(makeMessage(5, { wake: true }));
    expect(noMentions.wakeBadge.kind).toBe('wake_no_mentions');
    expect(noMentions.muteMentions).toBe(false);
    expect(noMentions.segments).toHaveLength(0);

    // Legacy wake=true message with mentions but no receipts still shows wake badge and no segments.
    const legacyWithMention = summarizeWakeReceipts(makeMessage(6, { wake: true, mentions: ['bob'] }));
    expect(legacyWithMention.wakeBadge.kind).toBe('wake');
    expect(legacyWithMention.segments).toHaveLength(0);

    // Long receipt lists collapse to the first 4 handles while keeping all handles in title.
    const many = summarizeWakeReceipts(
      makeMessage(7, {
        wake: true,
        mentions: ['all'],
        receipts: ['a', 'b', 'c', 'd', 'e', 'f'].map((handle) => ({ handle, status: 'offline' as const })),
      }),
    );
    expect(many.segments[0]?.text).toBe('未唤醒 @a、@b、@c、@d 等 6 人（离线）');
    expect(many.segments[0]?.title).toContain('@f');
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

  it('retains older sender pages across a sparse refresh but never joins disjoint windows', () => {
    const previous = { messages: [makeMessage(2), makeMessage(19), makeMessage(43)], has_more_history: false };
    const update = {
      messages: [makeMessage(43, { body: 'updated' }), makeMessage(97)],
      has_more_history: true,
    };
    const merged = mergeMemberHistory(previous, update);
    expect(merged.messages.map((m) => m.seq)).toEqual([2, 19, 43, 97]);
    expect(merged.messages[2]?.body).toBe('updated');
    expect(merged.has_more_history).toBe(false);
    const afterGap = { messages: [makeMessage(105), makeMessage(157)], has_more_history: true };
    expect(mergeMemberHistory(merged, afterGap)).toEqual(afterGap);
    const empty = { messages: [], has_more_history: false };
    expect(mergeMemberHistory(merged, empty)).toEqual(empty);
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

describe('ISO/IEC 18004 QR encoder round-trip decoder verification', () => {
  function gfEvalPoly(codewords: readonly number[], alphaPower: number): number {
    // Evaluate polynomial c_0*x^(n-1) + ... + c_(n-1) at alpha^alphaPower in GF(256) (poly 0x11D).
    let alphaPow = 1;
    for (let i = 0; i < alphaPower; i++) {
      alphaPow <<= 1;
      if ((alphaPow & 0x100) !== 0) alphaPow ^= 0x11d;
    }
    const mul = (a: number, b: number): number => {
      let res = 0;
      let aa = a;
      let bb = b;
      while (bb > 0) {
        if ((bb & 1) !== 0) res ^= aa;
        aa <<= 1;
        if ((aa & 0x100) !== 0) aa ^= 0x11d;
        bb >>>= 1;
      }
      return res;
    };
    let acc = 0;
    for (const cw of codewords) {
      acc = mul(acc, alphaPow) ^ cw;
    }
    return acc;
  }

  function decodeBytePayloadFromQr(matrix: readonly (readonly boolean[])[]): {
    readonly version: number;
    readonly ecLevel: number;
    readonly mask: number;
    readonly text: string;
  } {
    const size = matrix.length;
    const version = (size - 17) / 4;
    expect(Number.isInteger(version) && version >= 1 && version <= 12).toBe(true);

    // 1. Verify fixed dark module and alternating timing lines.
    expect(matrix[size - 8]?.[8]).toBe(true);
    for (let i = 8; i < size - 8; i++) {
      expect(matrix[6]?.[i]).toBe(i % 2 === 0);
      expect(matrix[i]?.[6]).toBe(i % 2 === 0);
    }

    // 2. Read both format copies and verify identical 15-bit BCH(15,5) codeword.
    const c1Pos: readonly (readonly [number, number])[] = [
      [0, 8], [1, 8], [2, 8], [3, 8], [4, 8], [5, 8], [7, 8], [8, 8],
      [8, 7], [8, 5], [8, 4], [8, 3], [8, 2], [8, 1], [8, 0],
    ];
    let fmt1 = 0;
    let fmt2 = 0;
    for (let i = 0; i < 15; i++) {
      const p = c1Pos[i];
      if (p && matrix[p[0]]?.[p[1]]) fmt1 |= 1 << i;
      const bit2 = i < 8 ? matrix[8]?.[size - 1 - i] : matrix[size - 15 + i]?.[8];
      if (bit2) fmt2 |= 1 << i;
    }
    expect(fmt1).toBe(fmt2);
    const unmaskedFmt = fmt1 ^ 0x5412;
    let bch = unmaskedFmt;
    for (let i = 4; i >= 0; i--) {
      if (((bch >>> (i + 10)) & 1) !== 0) bch ^= 0x537 << i;
    }
    expect(bch).toBe(0);
    const ecLevel = (unmaskedFmt >>> 13) & 0x3;
    const mask = (unmaskedFmt >>> 10) & 0x7;

    // 3. For V7+, verify both 18-bit version info copies satisfy BCH(18,6) and match version.
    if (version >= 7) {
      let v1 = 0;
      let v2 = 0;
      for (let i = 0; i < 18; i++) {
        const a = Math.floor(i / 3);
        const b = size - 11 + (i % 3);
        if (matrix[a]?.[b]) v1 |= 1 << i;
        if (matrix[b]?.[a]) v2 |= 1 << i;
      }
      expect(v1).toBe(v2);
      expect(v1 >>> 12).toBe(version);
      let vbch = v1;
      for (let i = 5; i >= 0; i--) {
        if (((vbch >>> (i + 12)) & 1) !== 0) vbch ^= 0x1f25 << i;
      }
      expect(vbch).toBe(0);
    }

    // 4. Mark function modules to extract raw data+EC codewords in zigzag order.
    const isFunc = Array.from({ length: size }, () => new Array<boolean>(size).fill(false));
    const markRect = (r0: number, c0: number, r1: number, c1: number) => {
      for (let r = Math.max(0, r0); r <= Math.min(size - 1, r1); r++) {
        for (let c = Math.max(0, c0); c <= Math.min(size - 1, c1); c++) {
          const row = isFunc[r];
          if (row) row[c] = true;
        }
      }
    };
    markRect(0, 0, 8, 8);
    markRect(0, size - 8, 8, size - 1);
    markRect(size - 8, 0, size - 1, 8);
    for (let i = 0; i < size; i++) {
      const r6 = isFunc[6];
      if (r6) r6[i] = true;
      const ri = isFunc[i];
      if (ri) ri[6] = true;
    }
    const alignCenters: Record<number, readonly number[]> = {
      1: [],
      2: [6, 18],
      3: [6, 22],
      4: [6, 26],
      5: [6, 30],
      6: [6, 34],
      7: [6, 22, 38],
      8: [6, 24, 42],
      9: [6, 26, 46],
      10: [6, 28, 50],
      11: [6, 30, 54],
      12: [6, 32, 58],
    };
    const centers = alignCenters[version] ?? [];
    for (let i = 0; i < centers.length; i++) {
      for (let j = 0; j < centers.length; j++) {
        if ((i === 0 && j === 0) || (i === 0 && j === centers.length - 1) || (i === centers.length - 1 && j === 0)) {
          continue;
        }
        const cr = centers[i];
        const cc = centers[j];
        if (cr !== undefined && cc !== undefined) markRect(cr - 2, cc - 2, cr + 2, cc + 2);
      }
    }
    if (version >= 7) {
      markRect(0, size - 11, 5, size - 9);
      markRect(size - 11, 0, size - 9, 5);
    }

    const maskBit = (r: number, c: number): boolean => {
      switch (mask) {
        case 0: return (r + c) % 2 === 0;
        case 1: return r % 2 === 0;
        case 2: return c % 3 === 0;
        case 3: return (r + c) % 3 === 0;
        case 4: return (Math.floor(r / 2) + Math.floor(c / 3)) % 2 === 0;
        case 5: return ((r * c) % 2) + ((r * c) % 3) === 0;
        case 6: return (((r * c) % 2) + ((r * c) % 3)) % 2 === 0;
        case 7: return (((r + c) % 2) + ((r * c) % 3)) % 2 === 0;
        default: return false;
      }
    };

    const bits: number[] = [];
    let upward = true;
    for (let right = size - 1; right >= 1; right -= 2) {
      if (right === 6) right = 5;
      for (let step = 0; step < size; step++) {
        const r = upward ? size - 1 - step : step;
        for (let dx = 0; dx < 2; dx++) {
          const c = right - dx;
          if (isFunc[r]?.[c]) continue;
          const raw = matrix[r]?.[c] ?? false;
          bits.push(raw !== maskBit(r, c) ? 1 : 0);
        }
      }
      upward = !upward;
    }

    const codewords: number[] = [];
    for (let i = 0; i + 8 <= bits.length; i += 8) {
      let cw = 0;
      for (let j = 0; j < 8; j++) cw = (cw << 1) | (bits[i + j] ?? 0);
      codewords.push(cw);
    }

    // 5. De-interleave blocks per ISO Table 9 (EC-M) and verify RS syndromes are all zero.
    const blockSpecs: Record<number, readonly [number, number, number, number, number]> = {
      1: [10, 1, 16, 0, 0],
      2: [16, 1, 28, 0, 0],
      3: [26, 1, 44, 0, 0],
      4: [18, 2, 32, 0, 0],
      5: [24, 2, 43, 0, 0],
      6: [16, 4, 27, 0, 0],
      7: [18, 4, 31, 0, 0],
      8: [22, 2, 38, 2, 39],
      9: [22, 3, 36, 2, 37],
      10: [26, 4, 43, 1, 44],
      11: [30, 1, 50, 4, 51],
      12: [22, 6, 36, 2, 37],
    };
    const [ecLen, g1b, g1d, g2b, g2d] = blockSpecs[version] ?? [0, 0, 0, 0, 0];
    const blocks: number[][] = [];
    const blockDataLens: number[] = [];
    for (let i = 0; i < g1b; i++) {
      blocks.push([]);
      blockDataLens.push(g1d);
    }
    for (let i = 0; i < g2b; i++) {
      blocks.push([]);
      blockDataLens.push(g2d);
    }
    let idx = 0;
    const maxD = Math.max(g1d, g2d);
    for (let pos = 0; pos < maxD; pos++) {
      for (let b = 0; b < blocks.length; b++) {
        if (pos < (blockDataLens[b] ?? 0)) {
          blocks[b]?.push(codewords[idx++] ?? 0);
        }
      }
    }
    for (let pos = 0; pos < ecLen; pos++) {
      for (let b = 0; b < blocks.length; b++) {
        blocks[b]?.push(codewords[idx++] ?? 0);
      }
    }
    for (const blk of blocks) {
      for (let power = 0; power < ecLen; power++) {
        expect(gfEvalPoly(blk, power)).toBe(0);
      }
    }

    // 6. Concatenate recovered data bytes and decode Byte-mode (0100) UTF-8 string.
    const dataBits: number[] = [];
    for (let b = 0; b < blocks.length; b++) {
      const blk = blocks[b] ?? [];
      const dLen = blockDataLens[b] ?? 0;
      for (let i = 0; i < dLen; i++) {
        const byte = blk[i] ?? 0;
        for (let bit = 7; bit >= 0; bit--) dataBits.push((byte >>> bit) & 1);
      }
    }
    const readBits = (offset: number, count: number): number => {
      let val = 0;
      for (let i = 0; i < count; i++) val = (val << 1) | (dataBits[offset + i] ?? 0);
      return val;
    };
    expect(readBits(0, 4)).toBe(0b0100);
    const countBits = version <= 9 ? 8 : 16;
    const byteLen = readBits(4, countBits);
    const out = new Uint8Array(byteLen);
    let cursor = 4 + countBits;
    for (let i = 0; i < byteLen; i++) {
      out[i] = readBits(cursor, 8);
      cursor += 8;
    }
    return { version, ecLevel, mask, text: new TextDecoder().decode(out) };
  }

  it('produces valid decodable ISO/IEC 18004 matrices with zero RS syndrome across V1, V4, and V7+ payloads', () => {
    const cases = [
      'ABCDE-FGHIJ',
      'https://desktop-c2s3b5v.tail480760.ts.net/?pair=K7M9P-2X4QN',
      'otpauth://totp/AgentAgora%3Amy-pc?algorithm=SHA1&digits=6&issuer=AgentAgora&period=30&secret=JBSWY3DPEHPK3PXPJBSWY3DPEHPK3PXP',
      'https://example.ts.net/?pair=' + 'A'.repeat(110),
    ];

    for (const payload of cases) {
      const matrix = encodeQrMatrix(payload);
      expect(matrix).not.toBeNull();
      if (!matrix) continue;
      const decoded = decodeBytePayloadFromQr(matrix);
      expect(decoded.ecLevel).toBe(0);
      expect(decoded.text).toBe(payload);

      const svg = encodeQrSvgPath(payload);
      expect(svg).not.toBeNull();
      expect(svg?.viewBoxSize).toBe(matrix.length + 8);
    }

    expect(encodeQrMatrix('')).toBeNull();
    expect(encodeQrMatrix('x'.repeat(300))).toBeNull();
  });

  it('extracts one-time pair query param while preserving other route params cleanly', () => {
    expect(extractPairCodeFromSearch('?pair=K7M9P-2X4QN&room=dev')).toEqual({
      pairCode: 'K7M9P-2X4QN',
      cleanedSearch: '?room=dev',
    });
    expect(extractPairCodeFromSearch('?pair=K7M9P-2X4QN')).toEqual({
      pairCode: 'K7M9P-2X4QN',
      cleanedSearch: '',
    });
    expect(extractPairCodeFromSearch('?room=dev')).toEqual({
      pairCode: '',
      cleanedSearch: '?room=dev',
    });
  });

  it('formats blackboard byte sizes and line/size metrics accurately', () => {
    expect(formatByteSize(0)).toBe('0 B');
    expect(formatByteSize(512)).toBe('512 B');
    expect(formatByteSize(1536)).toBe('1.5 KB');
    expect(formatByteSize(15 * 1024)).toBe('15 KB');
    expect(formatByteSize(2.5 * 1024 * 1024)).toBe('2.5 MB');
    expect(formatStateMetrics({ size_bytes: 0, lines: 0 })).toBe('空内容');
    expect(formatStateMetrics({ size_bytes: 2048, lines: 42 })).toBe('42 行 · 2.0 KB');
  });

  it('clears aborted loading states on collapse and invalidates cached entries on delete+recreate with same version', () => {
    const metaV1Old: StateMeta = {
      room: 'demo',
      key: 'plan',
      summary: 'v1 old',
      size_bytes: 10,
      lines: 1,
      version: 1,
      updated_at: '2026-12-11T10:00:00.000Z',
    };
    const revOld = stateRevisionKey(metaV1Old);

    // 1. Expand while empty -> schedules fetch.
    const step1 = reconcileBlackboardCache(
      [metaV1Old],
      new Set(['plan']),
      new Map(),
      new Set(),
    );
    expect(step1.entriesToFetch.map((m) => m.key)).toEqual(['plan']);

    // 2. Collapse while in-flight -> aborts fetch AND clears loading state so re-expand never stalls.
    const loadingMap = new Map<string, LoadedEntryState>([
      ['plan', { kind: 'loading', revision: revOld }],
    ]);
    const step2 = reconcileBlackboardCache(
      [metaV1Old],
      new Set(),
      loadingMap,
      new Set(['plan']),
    );
    expect(step2.keysToAbort).toEqual(['plan']);
    expect(step2.loadedChanged).toBe(true);
    expect(step2.nextLoaded.has('plan')).toBe(false);

    // 3. Re-expand at the exact same version -> must fetch cleanly instead of stalling.
    const step3 = reconcileBlackboardCache(
      [metaV1Old],
      new Set(['plan']),
      step2.nextLoaded,
      new Set(),
    );
    expect(step3.entriesToFetch.map((m) => m.key)).toEqual(['plan']);

    // 4. Delete + recreate within SSE debounce window keeps version=1 but changes updated_at -> must refetch.
    const readyMap = new Map<string, LoadedEntryState>([
      [
        'plan',
        {
          kind: 'ready',
          revision: revOld,
          entry: { ...metaV1Old, value: 'old body' },
        },
      ],
    ]);
    const metaV1Recreated: StateMeta = {
      ...metaV1Old,
      summary: 'v1 recreated',
      updated_at: '2026-12-11T10:00:00.050Z',
    };
    const step4 = reconcileBlackboardCache(
      [metaV1Recreated],
      new Set(['plan']),
      readyMap,
      new Set(),
    );
    expect(step4.entriesToFetch.map((m) => m.key)).toEqual(['plan']);

    // 5. Same revision failed state must NOT auto-retry in a loop, while a newer revision DOES trigger fetch.
    const failedMap = new Map<string, LoadedEntryState>([
      ['plan', { kind: 'failed', revision: revOld, error: 'network' }],
    ]);
    const step5Same = reconcileBlackboardCache(
      [metaV1Old],
      new Set(['plan']),
      failedMap,
      new Set(),
    );
    expect(step5Same.entriesToFetch).toEqual([]);
    const step5Newer = reconcileBlackboardCache(
      [metaV1Recreated],
      new Set(['plan']),
      failedMap,
      new Set(),
    );
    expect(step5Newer.entriesToFetch.map((m) => m.key)).toEqual(['plan']);

    // 6. Deleted key is aborted and purged from cache.
    const step6 = reconcileBlackboardCache([], new Set(['plan']), readyMap, new Set(['plan']));
    expect(step6.keysToAbort).toEqual(['plan']);
    expect(step6.loadedChanged).toBe(true);
    expect(step6.nextLoaded.size).toBe(0);
  });
});
