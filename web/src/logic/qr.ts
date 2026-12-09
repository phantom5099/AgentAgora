/**
 * Zero-dependency ISO/IEC 18004 QR Code encoder (Byte mode, Error Correction Level M, Versions 1–12).
 * Handles UTF-8 payloads up to 287 bytes (covers pairing URLs and otpauth:// 2FA URIs cleanly).
 */

interface VersionSpec {
  readonly version: number;
  readonly size: number;
  readonly ecPerBlock: number;
  readonly group1Blocks: number;
  readonly group1Data: number;
  readonly group2Blocks: number;
  readonly group2Data: number;
  readonly alignments: readonly number[];
}

// ISO/IEC 18004 Table 9 (EC Level M) & Annex E alignment pattern centers for Versions 1..12.
const VERSION_SPECS: readonly VersionSpec[] = [
  { version: 1, size: 21, ecPerBlock: 10, group1Blocks: 1, group1Data: 16, group2Blocks: 0, group2Data: 0, alignments: [] },
  { version: 2, size: 25, ecPerBlock: 16, group1Blocks: 1, group1Data: 28, group2Blocks: 0, group2Data: 0, alignments: [6, 18] },
  { version: 3, size: 29, ecPerBlock: 26, group1Blocks: 1, group1Data: 44, group2Blocks: 0, group2Data: 0, alignments: [6, 22] },
  { version: 4, size: 33, ecPerBlock: 18, group1Blocks: 2, group1Data: 32, group2Blocks: 0, group2Data: 0, alignments: [6, 26] },
  { version: 5, size: 37, ecPerBlock: 24, group1Blocks: 2, group1Data: 43, group2Blocks: 0, group2Data: 0, alignments: [6, 30] },
  { version: 6, size: 41, ecPerBlock: 16, group1Blocks: 4, group1Data: 27, group2Blocks: 0, group2Data: 0, alignments: [6, 34] },
  { version: 7, size: 45, ecPerBlock: 18, group1Blocks: 4, group1Data: 31, group2Blocks: 0, group2Data: 0, alignments: [6, 22, 38] },
  { version: 8, size: 49, ecPerBlock: 22, group1Blocks: 2, group1Data: 38, group2Blocks: 2, group2Data: 39, alignments: [6, 24, 42] },
  { version: 9, size: 53, ecPerBlock: 22, group1Blocks: 3, group1Data: 36, group2Blocks: 2, group2Data: 37, alignments: [6, 26, 46] },
  { version: 10, size: 57, ecPerBlock: 26, group1Blocks: 4, group1Data: 43, group2Blocks: 1, group2Data: 44, alignments: [6, 28, 50] },
  { version: 11, size: 61, ecPerBlock: 30, group1Blocks: 1, group1Data: 50, group2Blocks: 4, group2Data: 51, alignments: [6, 30, 54] },
  { version: 12, size: 65, ecPerBlock: 22, group1Blocks: 6, group1Data: 36, group2Blocks: 2, group2Data: 37, alignments: [6, 32, 58] },
];

// GF(256) lookup tables with primitive polynomial 0x11D.
const GF_EXP = new Uint8Array(512);
const GF_LOG = new Uint8Array(256);
(() => {
  let x = 1;
  for (let i = 0; i < 255; i++) {
    GF_EXP[i] = x;
    GF_LOG[x] = i;
    x <<= 1;
    if ((x & 0x100) !== 0) {
      x ^= 0x11d;
    }
  }
  for (let i = 255; i < 512; i++) {
    GF_EXP[i] = GF_EXP[i - 255] ?? 0;
  }
})();

function gfMul(a: number, b: number): number {
  if (a === 0 || b === 0) return 0;
  const logA = GF_LOG[a] ?? 0;
  const logB = GF_LOG[b] ?? 0;
  return GF_EXP[logA + logB] ?? 0;
}

function rsGeneratorPoly(degree: number): number[] {
  let poly = [1];
  for (let i = 0; i < degree; i++) {
    const next = new Array<number>(poly.length + 1).fill(0);
    const factor = GF_EXP[i] ?? 1;
    for (let j = 0; j < poly.length; j++) {
      const coeff = poly[j] ?? 0;
      next[j] = (next[j] ?? 0) ^ coeff;
      next[j + 1] = (next[j + 1] ?? 0) ^ gfMul(coeff, factor);
    }
    poly = next;
  }
  return poly;
}

function rsComputeRemainder(data: readonly number[], ecCount: number): number[] {
  const gen = rsGeneratorPoly(ecCount);
  const rem = new Array<number>(ecCount).fill(0);
  for (const byte of data) {
    const factor = byte ^ (rem[0] ?? 0);
    rem.shift();
    rem.push(0);
    if (factor !== 0) {
      for (let i = 0; i < ecCount; i++) {
        rem[i] = (rem[i] ?? 0) ^ gfMul(gen[i + 1] ?? 0, factor);
      }
    }
  }
  return rem;
}

function selectVersion(byteLen: number): VersionSpec | null {
  for (const spec of VERSION_SPECS) {
    const totalDataCodewords = spec.group1Blocks * spec.group1Data + spec.group2Blocks * spec.group2Data;
    const countBits = spec.version <= 9 ? 8 : 16;
    const capacityBytes = Math.floor((totalDataCodewords * 8 - 4 - countBits) / 8);
    if (byteLen <= capacityBytes) {
      return spec;
    }
  }
  return null;
}

function pushBits(bits: number[], value: number, count: number): void {
  for (let i = count - 1; i >= 0; i--) {
    bits.push((value >>> i) & 1);
  }
}

function buildCodewords(bytes: Uint8Array, spec: VersionSpec): number[] {
  const totalDataCodewords = spec.group1Blocks * spec.group1Data + spec.group2Blocks * spec.group2Data;
  const totalDataBits = totalDataCodewords * 8;
  const countBits = spec.version <= 9 ? 8 : 16;

  const bits: number[] = [];
  // Mode indicator 0100 = Byte mode.
  pushBits(bits, 0b0100, 4);
  pushBits(bits, bytes.length, countBits);
  for (const b of bytes) {
    pushBits(bits, b, 8);
  }

  // Up to 4 terminator zero bits, then align to byte boundary.
  const termLen = Math.min(4, totalDataBits - bits.length);
  pushBits(bits, 0, termLen);
  while (bits.length % 8 !== 0) {
    bits.push(0);
  }

  const dataCodewords: number[] = [];
  for (let i = 0; i < bits.length; i += 8) {
    let cw = 0;
    for (let j = 0; j < 8; j++) {
      cw = (cw << 1) | (bits[i + j] ?? 0);
    }
    dataCodewords.push(cw);
  }

  // Pad codewords alternate 0xEC and 0x11.
  let padIdx = 0;
  while (dataCodewords.length < totalDataCodewords) {
    dataCodewords.push(padIdx % 2 === 0 ? 0xec : 0x11);
    padIdx++;
  }

  const dataBlocks: number[][] = [];
  const ecBlocks: number[][] = [];
  let offset = 0;
  for (let i = 0; i < spec.group1Blocks; i++) {
    const blk = dataCodewords.slice(offset, offset + spec.group1Data);
    offset += spec.group1Data;
    dataBlocks.push(blk);
    ecBlocks.push(rsComputeRemainder(blk, spec.ecPerBlock));
  }
  for (let i = 0; i < spec.group2Blocks; i++) {
    const blk = dataCodewords.slice(offset, offset + spec.group2Data);
    offset += spec.group2Data;
    dataBlocks.push(blk);
    ecBlocks.push(rsComputeRemainder(blk, spec.ecPerBlock));
  }

  // Interleave data codewords across blocks, then interleave EC codewords.
  const out: number[] = [];
  const maxDataLen = Math.max(spec.group1Data, spec.group2Data);
  for (let i = 0; i < maxDataLen; i++) {
    for (const blk of dataBlocks) {
      const cw = blk[i];
      if (cw !== undefined) out.push(cw);
    }
  }
  for (let i = 0; i < spec.ecPerBlock; i++) {
    for (const blk of ecBlocks) {
      const cw = blk[i];
      if (cw !== undefined) out.push(cw);
    }
  }
  return out;
}

function makeBoolGrid(size: number): boolean[][] {
  return Array.from({ length: size }, () => new Array<boolean>(size).fill(false));
}

function setFunc(
  modules: boolean[][],
  isFunc: boolean[][],
  row: number,
  col: number,
  dark: boolean,
): void {
  const mRow = modules[row];
  const fRow = isFunc[row];
  if (!mRow || !fRow || col < 0 || col >= mRow.length) return;
  mRow[col] = dark;
  fRow[col] = true;
}

function drawFinder(modules: boolean[][], isFunc: boolean[][], top: number, left: number): void {
  for (let dr = -1; dr <= 7; dr++) {
    for (let dc = -1; dc <= 7; dc++) {
      const r = top + dr;
      const c = left + dc;
      if (r < 0 || c < 0 || r >= modules.length || c >= modules.length) continue;
      const inSquare = dr >= 0 && dr <= 6 && dc >= 0 && dc <= 6;
      const dark =
        inSquare &&
        (dr === 0 || dr === 6 || dc === 0 || dc === 6 || (dr >= 2 && dr <= 4 && dc >= 2 && dc <= 4));
      setFunc(modules, isFunc, r, c, dark);
    }
  }
}

function drawAlignment(modules: boolean[][], isFunc: boolean[][], centerR: number, centerC: number): void {
  for (let dr = -2; dr <= 2; dr++) {
    for (let dc = -2; dc <= 2; dc++) {
      const dist = Math.max(Math.abs(dr), Math.abs(dc));
      setFunc(modules, isFunc, centerR + dr, centerC + dc, dist !== 1);
    }
  }
}

function computeFormatBits(mask: number): number {
  // EC Level M = 0b00; 5-bit data = (0 << 3) | mask.
  const data = mask & 0x7;
  let rem = data << 10;
  for (let i = 4; i >= 0; i--) {
    if (((rem >>> (i + 10)) & 1) !== 0) {
      rem ^= 0x537 << i;
    }
  }
  return ((data << 10) | rem) ^ 0x5412;
}

function drawFormatBits(modules: boolean[][], isFunc: boolean[][], mask: number): void {
  const size = modules.length;
  const bits = computeFormatBits(mask);
  const bitAt = (idx: number): boolean => ((bits >>> idx) & 1) !== 0;

  // Copy 1 around top-left finder (MSB bit 14 at (8,0) down to LSB bit 0 at (0,8)).
  const copy1: readonly (readonly [number, number])[] = [
    [0, 8], [1, 8], [2, 8], [3, 8], [4, 8], [5, 8], [7, 8], [8, 8],
    [8, 7], [8, 5], [8, 4], [8, 3], [8, 2], [8, 1], [8, 0],
  ];
  for (let i = 0; i < 15; i++) {
    const pos = copy1[i];
    if (pos) setFunc(modules, isFunc, pos[0], pos[1], bitAt(i));
  }

  // Copy 2 split across top-right (LSB..bit 7) and bottom-left (bit 8..MSB).
  for (let i = 0; i < 8; i++) {
    setFunc(modules, isFunc, 8, size - 1 - i, bitAt(i));
  }
  for (let i = 8; i < 15; i++) {
    setFunc(modules, isFunc, size - 15 + i, 8, bitAt(i));
  }
  // Fixed dark module at (size - 8, 8).
  setFunc(modules, isFunc, size - 8, 8, true);
}

function drawVersionBits(modules: boolean[][], isFunc: boolean[][], version: number): void {
  if (version < 7) return;
  const size = modules.length;
  let rem = version << 12;
  for (let i = 5; i >= 0; i--) {
    if (((rem >>> (i + 12)) & 1) !== 0) {
      rem ^= 0x1f25 << i;
    }
  }
  const bits = (version << 12) | rem;
  for (let i = 0; i < 18; i++) {
    const dark = ((bits >>> i) & 1) !== 0;
    const a = Math.floor(i / 3);
    const b = size - 11 + (i % 3);
    setFunc(modules, isFunc, a, b, dark);
    setFunc(modules, isFunc, b, a, dark);
  }
}

function drawFunctionPatterns(modules: boolean[][], isFunc: boolean[][], spec: VersionSpec): void {
  const size = spec.size;
  drawFinder(modules, isFunc, 0, 0);
  drawFinder(modules, isFunc, 0, size - 7);
  drawFinder(modules, isFunc, size - 7, 0);

  // Timing patterns along row 6 and col 6.
  for (let i = 8; i < size - 8; i++) {
    const dark = i % 2 === 0;
    setFunc(modules, isFunc, 6, i, dark);
    setFunc(modules, isFunc, i, 6, dark);
  }

  // Alignment patterns (skipping corners occupied by finders).
  const lastIdx = spec.alignments.length - 1;
  for (let i = 0; i < spec.alignments.length; i++) {
    for (let j = 0; j < spec.alignments.length; j++) {
      const isCorner = (i === 0 && j === 0) || (i === 0 && j === lastIdx) || (i === lastIdx && j === 0);
      if (isCorner) continue;
      const r = spec.alignments[i];
      const c = spec.alignments[j];
      if (r !== undefined && c !== undefined) {
        drawAlignment(modules, isFunc, r, c);
      }
    }
  }

  // Reserve format & version cells before data placement.
  drawFormatBits(modules, isFunc, 0);
  drawVersionBits(modules, isFunc, spec.version);
}

function placeDataBits(modules: boolean[][], isFunc: boolean[][], codewords: readonly number[]): void {
  const size = modules.length;
  let bitIdx = 0;
  const totalBits = codewords.length * 8;
  let upward = true;

  for (let right = size - 1; right >= 1; right -= 2) {
    if (right === 6) right = 5;
    for (let step = 0; step < size; step++) {
      const row = upward ? size - 1 - step : step;
      for (let dx = 0; dx < 2; dx++) {
        const col = right - dx;
        if (isFunc[row]?.[col]) continue;
        let dark = false;
        if (bitIdx < totalBits) {
          const cw = codewords[bitIdx >>> 3] ?? 0;
          dark = ((cw >>> (7 - (bitIdx & 7))) & 1) !== 0;
          bitIdx++;
        }
        const mRow = modules[row];
        if (mRow) mRow[col] = dark;
      }
    }
    upward = !upward;
  }
}

function maskInvert(mask: number, r: number, c: number): boolean {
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
}

function applyMask(base: boolean[][], isFunc: boolean[][], mask: number): boolean[][] {
  const size = base.length;
  const out = makeBoolGrid(size);
  for (let r = 0; r < size; r++) {
    const outRow = out[r];
    const baseRow = base[r];
    const funcRow = isFunc[r];
    if (!outRow || !baseRow || !funcRow) continue;
    for (let c = 0; c < size; c++) {
      const dark = baseRow[c] ?? false;
      outRow[c] = funcRow[c] ? dark : dark !== maskInvert(mask, r, c);
    }
  }
  drawFormatBits(out, isFunc, mask);
  return out;
}

function scoreLine(line: readonly boolean[]): number {
  let penalty = 0;
  let runColor = false;
  let runLen = 0;
  for (let i = 0; i < line.length; i++) {
    const cell = line[i] ?? false;
    if (i === 0 || cell !== runColor) {
      if (runLen >= 5) penalty += 3 + (runLen - 5);
      runColor = cell;
      runLen = 1;
    } else {
      runLen++;
    }
  }
  if (runLen >= 5) penalty += 3 + (runLen - 5);

  for (let i = 0; i <= line.length - 11; i++) {
    const p1 =
      (line[i] ?? false) &&
      !(line[i + 1] ?? false) &&
      (line[i + 2] ?? false) &&
      (line[i + 3] ?? false) &&
      (line[i + 4] ?? false) &&
      !(line[i + 5] ?? false) &&
      (line[i + 6] ?? false) &&
      !(line[i + 7] ?? false) &&
      !(line[i + 8] ?? false) &&
      !(line[i + 9] ?? false) &&
      !(line[i + 10] ?? false);
    const p2 =
      !(line[i] ?? false) &&
      !(line[i + 1] ?? false) &&
      !(line[i + 2] ?? false) &&
      !(line[i + 3] ?? false) &&
      (line[i + 4] ?? false) &&
      !(line[i + 5] ?? false) &&
      (line[i + 6] ?? false) &&
      (line[i + 7] ?? false) &&
      (line[i + 8] ?? false) &&
      !(line[i + 9] ?? false) &&
      (line[i + 10] ?? false);
    if (p1 || p2) penalty += 40;
  }
  return penalty;
}

function penaltyScore(grid: boolean[][]): number {
  const size = grid.length;
  let penalty = 0;
  let darkCount = 0;

  for (let r = 0; r < size; r++) {
    const row = grid[r];
    if (!row) continue;
    penalty += scoreLine(row);
    for (let c = 0; c < size; c++) {
      if (row[c]) darkCount++;
    }
  }

  for (let c = 0; c < size; c++) {
    const col: boolean[] = [];
    for (let r = 0; r < size; r++) {
      col.push(grid[r]?.[c] ?? false);
    }
    penalty += scoreLine(col);
  }

  for (let r = 0; r < size - 1; r++) {
    for (let c = 0; c < size - 1; c++) {
      const v = grid[r]?.[c] ?? false;
      if (v === (grid[r]?.[c + 1] ?? false) && v === (grid[r + 1]?.[c] ?? false) && v === (grid[r + 1]?.[c + 1] ?? false)) {
        penalty += 3;
      }
    }
  }

  const ratio = (darkCount * 100) / (size * size);
  const k = Math.floor(Math.abs(ratio - 50) / 5);
  penalty += k * 10;
  return penalty;
}

export interface QrSvgData {
  readonly viewBoxSize: number;
  readonly path: string;
}

/**
 * Encodes UTF-8 text into a boolean QR module matrix (EC Level M, Versions 1..12).
 * Returns null if text is empty or exceeds Version 12 Byte-mode capacity (287 bytes).
 */
export function encodeQrMatrix(text: string): readonly (readonly boolean[])[] | null {
  if (!text) return null;
  const bytes = new TextEncoder().encode(text);
  const spec = selectVersion(bytes.length);
  if (!spec) return null;

  const codewords = buildCodewords(bytes, spec);
  const modules = makeBoolGrid(spec.size);
  const isFunc = makeBoolGrid(spec.size);
  drawFunctionPatterns(modules, isFunc, spec);
  placeDataBits(modules, isFunc, codewords);

  let bestGrid = applyMask(modules, isFunc, 0);
  let bestScore = penaltyScore(bestGrid);

  for (let mask = 1; mask < 8; mask++) {
    const candidate = applyMask(modules, isFunc, mask);
    const score = penaltyScore(candidate);
    if (score < bestScore) {
      bestScore = score;
      bestGrid = candidate;
    }
  }
  return bestGrid;
}

/**
 * Encodes UTF-8 text into a single compact SVG path with a standard 4-module quiet zone.
 */
export function encodeQrSvgPath(text: string): QrSvgData | null {
  const matrix = encodeQrMatrix(text);
  if (!matrix) return null;
  const quiet = 4;
  const parts: string[] = [];
  for (let r = 0; r < matrix.length; r++) {
    const row = matrix[r];
    if (!row) continue;
    let c = 0;
    while (c < row.length) {
      if (!row[c]) {
        c++;
        continue;
      }
      const start = c;
      while (c < row.length && row[c]) c++;
      const run = c - start;
      parts.push(`M${start + quiet},${r + quiet}h${run}v1h-${run}z`);
    }
  }
  return {
    viewBoxSize: matrix.length + quiet * 2,
    path: parts.join(''),
  };
}
