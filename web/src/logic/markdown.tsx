import { Fragment, type ComponentChildren } from 'preact';
import { isSafeHttpUrl } from './format';

const FENCE_OPEN_RE = /^```/;
const FENCE_CLOSE_RE = /^```\s*$/;
const HEADING_RE = /^(#{1,3})\s+(.*)$/;
const QUOTE_RE = /^>\s?(.*)$/;
const CHECKLIST_RE = /^\s*[-*]\s+\[([ xX])\](?:\s+(.*)|\s*)$/;
const UL_RE = /^\s*[-*]\s+(.*)$/;
const OL_RE = /^\s*\d+\.\s+(.*)$/;

function isBlockStart(line: string): boolean {
  return (
    FENCE_OPEN_RE.test(line) ||
    HEADING_RE.test(line) ||
    QUOTE_RE.test(line) ||
    CHECKLIST_RE.test(line) ||
    UL_RE.test(line) ||
    OL_RE.test(line)
  );
}

/**
 * Pure safe Markdown parser -> Preact VNodes.
 * Never uses dangerouslySetInnerHTML, making raw HTML / XSS injection impossible.
 * Every branch strictly advances `i` so malformed or empty-marker lines can never loop infinitely.
 */
export function renderMarkdown(
  source: string,
  onCopyCode?: (code: string) => void,
): ComponentChildren[] {
  const lines = source.replace(/\r\n/g, '\n').split('\n');
  const blocks: ComponentChildren[] = [];
  let i = 0;

  while (i < lines.length) {
    const startI = i;
    const line = lines[i];
    if (line === undefined) break;

    if (line.trim() === '') {
      i += 1;
      continue;
    }

    // Fenced code block: matches any opening ``` line (including info strings with spaces).
    if (FENCE_OPEN_RE.test(line)) {
      const rest = line.slice(3);
      // Single-line ```code``` fence
      if (rest.includes('```') && rest.trimEnd().endsWith('```') && rest.trim().length > 3) {
        const inlineBlock = rest.trim().slice(0, -3).trim();
        blocks.push(
          <pre class="md-pre" key={`code-${i}`}>
            <code>{inlineBlock}</code>
          </pre>,
        );
        i += 1;
        continue;
      }
      const codeLines: string[] = [];
      i += 1;
      while (i < lines.length) {
        const cur = lines[i];
        if (cur === undefined || FENCE_CLOSE_RE.test(cur)) break;
        codeLines.push(cur);
        i += 1;
      }
      if (i < lines.length) i += 1;
      const codeText = codeLines.join('\n');
      blocks.push(
        <pre class="md-pre" key={`code-${startI}`}>
          {onCopyCode ? (
            <button
              type="button"
              class="md-pre-copy"
              onClick={() => onCopyCode(codeText)}
            >
              复制
            </button>
          ) : null}
          <code>{codeText}</code>
        </pre>,
      );
      continue;
    }

    // Headings # / ## / ###
    const headingMatch = line.match(HEADING_RE);
    if (headingMatch && headingMatch[1] !== undefined && headingMatch[2] !== undefined) {
      const level = headingMatch[1].length;
      const text = headingMatch[2].trim();
      if (text) {
        blocks.push(
          <div class={`md-h md-h${level}`} key={`h-${startI}`}>
            {renderInline(text)}
          </div>,
        );
      }
      i += 1;
      continue;
    }

    // Blockquote
    if (QUOTE_RE.test(line)) {
      const quoteLines: string[] = [];
      while (i < lines.length) {
        const cur = lines[i];
        if (cur === undefined) break;
        const qm = cur.match(QUOTE_RE);
        if (!qm || qm[1] === undefined) break;
        quoteLines.push(qm[1]);
        i += 1;
      }
      blocks.push(
        <blockquote class="md-quote" key={`q-${startI}`}>
          {renderInline(quoteLines.join(' '))}
        </blockquote>,
      );
      continue;
    }

    // Task checklist (- [x] / - [ ])
    if (CHECKLIST_RE.test(line)) {
      const items: { done: boolean; text: string }[] = [];
      while (i < lines.length) {
        const cur = lines[i];
        if (cur === undefined) break;
        const m = cur.match(CHECKLIST_RE);
        if (!m || m[1] === undefined) break;
        items.push({ done: m[1].toLowerCase() === 'x', text: m[2] ?? '' });
        i += 1;
      }
      blocks.push(
        <ul class="md-checklist" key={`chk-${startI}`}>
          {items.map((it, idx) => (
            <li class="md-check-item" key={idx}>
              <span class={`md-check-box ${it.done ? 'md-check-done' : 'md-check-todo'}`}>
                {it.done ? '✓' : ''}
              </span>
              <span>{renderInline(it.text)}</span>
            </li>
          ))}
        </ul>,
      );
      continue;
    }

    // Unordered list
    if (UL_RE.test(line)) {
      const items: string[] = [];
      while (i < lines.length) {
        const cur = lines[i];
        if (cur === undefined) break;
        const m = cur.match(UL_RE);
        if (!m || m[1] === undefined) break;
        items.push(m[1]);
        i += 1;
      }
      blocks.push(
        <ul class="md-list" key={`ul-${startI}`}>
          {items.map((t, idx) => (
            <li key={idx}>{renderInline(t)}</li>
          ))}
        </ul>,
      );
      continue;
    }

    // Ordered list
    if (OL_RE.test(line)) {
      const items: string[] = [];
      while (i < lines.length) {
        const cur = lines[i];
        if (cur === undefined) break;
        const m = cur.match(OL_RE);
        if (!m || m[1] === undefined) break;
        items.push(m[1]);
        i += 1;
      }
      blocks.push(
        <ol class="md-list" key={`ol-${startI}`}>
          {items.map((t, idx) => (
            <li key={idx}>{renderInline(t)}</li>
          ))}
        </ol>,
      );
      continue;
    }

    // Regular paragraph (always consumes at least the current line)
    const paraLines: string[] = [line];
    i += 1;
    while (i < lines.length) {
      const cur = lines[i];
      if (cur === undefined || cur.trim() === '' || isBlockStart(cur)) break;
      paraLines.push(cur);
      i += 1;
    }
    blocks.push(
      <p class="md-p" key={`p-${startI}`}>
        {paraLines.map((pl, idx) => (
          <Fragment key={idx}>
            {idx > 0 ? <br /> : null}
            {renderInline(pl)}
          </Fragment>
        ))}
      </p>,
    );

    // Defensive progress guard so future regex edits can never introduce an infinite loop.
    if (i <= startI) {
      i = startI + 1;
    }
  }

  return blocks;
}

// Combined safe inline token regex: inline code, markdown link, bold, italic, bare https URL, @mention.
const INLINE_RE =
  /(`[^`\n]+`)|(\[([^\]]+)\]\(([^)\s]+)\))|(\*\*[^*\n]+\*\*)|(\*[^*\n]+\*)|(https?:\/\/[^\s<>()]+)|((?:^|[\s([{"'，。：；、])@[a-zA-Z0-9][a-zA-Z0-9._-]{0,63})/g;

function renderInline(text: string): ComponentChildren[] {
  const out: ComponentChildren[] = [];
  let lastIndex = 0;
  let keyIdx = 0;

  for (const match of text.matchAll(INLINE_RE)) {
    const start = match.index ?? 0;
    if (start > lastIndex) {
      out.push(text.slice(lastIndex, start));
    }

    const [full, codeTok, mdLink, linkLabel, linkHref, boldTok, italicTok, bareUrl, mentionTok] = match;

    if (codeTok) {
      out.push(
        <code class="inline-code" key={`ic-${keyIdx++}`}>
          {codeTok.slice(1, -1)}
        </code>,
      );
    } else if (mdLink && linkLabel && linkHref) {
      if (isSafeHttpUrl(linkHref)) {
        out.push(
          <a href={linkHref} target="_blank" rel="noopener noreferrer" key={`lk-${keyIdx++}`}>
            {linkLabel}
          </a>,
        );
      } else {
        out.push(linkLabel);
      }
    } else if (boldTok) {
      out.push(<strong key={`b-${keyIdx++}`}>{boldTok.slice(2, -2)}</strong>);
    } else if (italicTok) {
      out.push(<em key={`em-${keyIdx++}`}>{italicTok.slice(1, -1)}</em>);
    } else if (bareUrl && isSafeHttpUrl(bareUrl)) {
      out.push(
        <a href={bareUrl} target="_blank" rel="noopener noreferrer" key={`u-${keyIdx++}`}>
          {bareUrl}
        </a>,
      );
    } else if (mentionTok) {
      const atIdx = mentionTok.indexOf('@');
      if (atIdx > 0) {
        out.push(mentionTok.slice(0, atIdx));
      }
      out.push(
        <span class="mention" key={`m-${keyIdx++}`}>
          {mentionTok.slice(atIdx)}
        </span>,
      );
    } else {
      out.push(full);
    }

    lastIndex = start + full.length;
  }

  if (lastIndex < text.length) {
    out.push(text.slice(lastIndex));
  }
  return out;
}

export function tryPrettyJSON(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed.startsWith('{') && !trimmed.startsWith('[')) return null;
  try {
    const parsed: unknown = JSON.parse(trimmed);
    return JSON.stringify(parsed, null, 2);
  } catch {
    return null;
  }
}
