import type { ActiveWake, Member, Message } from '../api/types';
import { isPendingSummon } from './format';

export interface TopologyNode {
  handle: string;
  x: number;
  y: number;
  status: 'waking_l3' | 'waiting' | 'busy' | 'active' | 'pending' | 'offline';
}

export interface TopologyEdge {
  from: string;
  to: string;
  count: number;
  lastSeq: number;
}

export interface TopologyGraph {
  nodes: TopologyNode[];
  edges: TopologyEdge[];
  height: number;
}

export function buildTopology(
  members: Member[],
  messages: Message[],
  activeWakes: ActiveWake[] = [],
): TopologyGraph {
  const wakeByHandle = new Map(activeWakes.map((w) => [w.handle, w]));
  const memberByHandle = new Map(members.map((m) => [m.handle, m]));

  const handles: string[] = [];
  const seen = new Set<string>();
  const addHandle = (h: string) => {
    if (!h || h === 'all' || h === 'summon' || seen.has(h)) return;
    seen.add(h);
    handles.push(h);
  };

  // Prioritize active/waiting/busy members, then pending, then offline participants.
  const orderedMembers = [...members].sort((a, b) => {
    const rank = (m: Member) => {
      if (m.presence === 'waiting' || m.presence === 'busy' || m.presence === 'active') return 0;
      if (isPendingSummon(m)) return 1;
      return 2;
    };
    return rank(a) - rank(b) || a.handle.localeCompare(b.handle);
  });
  for (const m of orderedMembers) {
    addHandle(m.handle);
  }

  const edgeMap = new Map<string, TopologyEdge>();
  for (const msg of messages) {
    if (!msg.mentions || msg.mentions.length === 0) continue;
    const from = msg.sender_handle;
    if (from === 'summon') continue;
    addHandle(from);
    for (const rawTarget of msg.mentions) {
      if (rawTarget === 'all') {
        for (const m of members) {
          if (m.handle === from) continue;
          const key = `${from}->${m.handle}`;
          const prev = edgeMap.get(key);
          edgeMap.set(key, {
            from,
            to: m.handle,
            count: (prev?.count ?? 0) + 1,
            lastSeq: Math.max(prev?.lastSeq ?? 0, msg.seq),
          });
        }
        continue;
      }
      if (rawTarget === from) continue;
      addHandle(rawTarget);
      const key = `${from}->${rawTarget}`;
      const prev = edgeMap.get(key);
      edgeMap.set(key, {
        from,
        to: rawTarget,
        count: (prev?.count ?? 0) + 1,
        lastSeq: Math.max(prev?.lastSeq ?? 0, msg.seq),
      });
    }
  }

  // Keep graph clean by capping rendered nodes at 6 (most active first).
  const capped = handles.slice(0, 6);
  const cappedSet = new Set(capped);

  const count = capped.length;
  const width = 288;
  const height = count <= 2 ? 78 : count <= 4 ? 124 : 176;
  const cx = width / 2;
  const cy = height / 2;
  const rx = count <= 2 ? 84 : 92;
  const ry = count <= 2 ? 0 : count <= 4 ? 32 : 60;

  const nodes: TopologyNode[] = capped.map((handle, idx) => {
    let x = cx;
    let y = cy;
    if (count === 2) {
      x = idx === 0 ? 64 : width - 64;
      y = cy;
    } else if (count > 2) {
      // Place nodes neatly starting top-left clockwise for crisp symmetry.
      const angle = Math.PI + (2 * Math.PI * idx) / count + (count === 4 ? Math.PI / 4 : -Math.PI / 2);
      x = Math.round(cx + rx * Math.cos(angle));
      y = Math.round(cy + ry * Math.sin(angle));
    }

    const mem = memberByHandle.get(handle);
    let status: TopologyNode['status'] = 'offline';
    if (wakeByHandle.has(handle)) {
      status = 'waking_l3';
    } else if (mem) {
      if (mem.presence === 'offline' && isPendingSummon(mem)) {
        status = 'pending';
      } else {
        status = mem.presence;
      }
    }
    return { handle, x, y, status };
  });

  const edges = Array.from(edgeMap.values())
    .filter((e) => cappedSet.has(e.from) && cappedSet.has(e.to))
    .sort((a, b) => b.lastSeq - a.lastSeq || b.count - a.count);

  return { nodes, edges, height };
}

export function messageMatchesEdge(msg: Message, edge: { from: string; to: string }): boolean {
  if (msg.sender_handle !== edge.from) return false;
  if (!msg.mentions || msg.mentions.length === 0) return false;
  return msg.mentions.includes(edge.to) || msg.mentions.includes('all');
}
