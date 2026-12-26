// SPDX-License-Identifier: Apache-2.0

/**
 * RayFlock Viewport Frame (RFVF) 36-byte big-endian binary protocol.
 * Mirrors internal/protocol/frame.go bit-for-bit.
 *
 * Byte layout (Big-Endian):
 *   0..3   Magic ("RFVF")
 *   4      uint8  version (0x01)
 *   5      uint8  codec (0x01=WebP_SDR8, 0x02=RGBA8_RAW, 0x03=RGBA16F_ZSTD, 0x04=PNG_SDR8)
 *   6      uint8  flags (bit0=isFinal, bit1=isDenoised, bit2=hasAlpha, bit3=isDisplayReferred)
 *   7      uint8  reserved (0x00)
 *   8..11  uint32 epoch
 *   12..19 uint64 rev (BigInt)
 *   20..23 uint32 samplesDone
 *   24..27 uint32 samplesTarget
 *   28..29 uint16 width
 *   30..31 uint16 height
 *   32..35 uint32 elapsedMs
 *   36..N  payload bytes
 */

export const RFVF_MAGIC = 'RFVF';
export const RFVF_MAGIC_BYTES = [0x52, 0x46, 0x56, 0x46] as const;
export const RFVT_MAGIC = 'RFVT';
export const RFVT_MAGIC_BYTES = [0x52, 0x46, 0x56, 0x54] as const;
export const RFVF_VERSION = 0x01;
export const RFVF_HEADER_SIZE = 36;
export const RFVT_HEADER_SIZE = 52;
export const RFVF_MAX_PAYLOAD_BYTES = 64 * 1024 * 1024;

export const RFVFCodec = {
  WebP_SDR8: 0x01,
  RGBA8_RAW: 0x02,
  RGBA16F_ZSTD: 0x03,
  PNG_SDR8: 0x04,
} as const;

export type RFVFCodecCode = (typeof RFVFCodec)[keyof typeof RFVFCodec];
export type RFVFCodecName = keyof typeof RFVFCodec;

export const RFVFFlagBits = {
  IS_FINAL: 1 << 0,
  IS_DENOISED: 1 << 1,
  HAS_ALPHA: 1 << 2,
  IS_DISPLAY_REFERRED: 1 << 3,
} as const;

export interface RFVFFlags {
  raw: number;
  isFinal: boolean;
  isDenoised: boolean;
  hasAlpha: boolean;
  isDisplayReferred: boolean;
}

export interface RFVTTileInfo {
  tileId: number;
  totalTiles: number;
  x: number;
  y: number;
  canvasW: number;
  canvasH: number;
  workerSlot: number;
}

export interface RFVFFrame {
  version: number;
  codec: RFVFCodecCode;
  codecName: RFVFCodecName;
  flags: RFVFFlags;
  reserved: number;
  epoch: number;
  rev: bigint;
  samplesDone: number;
  samplesTarget: number;
  width: number;
  height: number;
  elapsedMs: number;
  payload: Uint8Array;
  tile?: RFVTTileInfo;
}

export interface RFVFEncodeHeader {
  version?: number;
  codec: RFVFCodecCode;
  flags?: Partial<Omit<RFVFFlags, 'raw'>> & { raw?: number };
  reserved?: number;
  epoch: number;
  rev: bigint;
  samplesDone: number;
  samplesTarget: number;
  width: number;
  height: number;
  elapsedMs: number;
}

export type RFVFErrorCode =
  | 'SHORT_BUFFER'
  | 'INVALID_MAGIC'
  | 'UNSUPPORTED_VERSION'
  | 'UNSUPPORTED_CODEC'
  | 'PAYLOAD_TOO_LARGE'
  | 'INVALID_HEADER_FIELD';

export class RFVFParseError extends Error {
  readonly code: RFVFErrorCode;

  constructor(code: RFVFErrorCode, message: string) {
    super(message);
    this.name = 'RFVFParseError';
    this.code = code;
  }
}

const CODEC_NAME_BY_CODE: Record<number, RFVFCodecName> = {
  [RFVFCodec.WebP_SDR8]: 'WebP_SDR8',
  [RFVFCodec.RGBA8_RAW]: 'RGBA8_RAW',
  [RFVFCodec.RGBA16F_ZSTD]: 'RGBA16F_ZSTD',
  [RFVFCodec.PNG_SDR8]: 'PNG_SDR8',
};

export function isValidRFVFCodec(code: number): code is RFVFCodecCode {
  return Object.prototype.hasOwnProperty.call(CODEC_NAME_BY_CODE, code);
}

function validateFlags(raw: number) {
  if (!Number.isInteger(raw) || raw < 0 || raw > 0x0f) {
    throw new RFVFParseError('INVALID_HEADER_FIELD', 'Unknown RFVF flag bits');
  }
}

export function decodeRFVFFlags(raw: number): RFVFFlags {
  validateFlags(raw);
  return {
    raw: raw & 0xff,
    isFinal: (raw & RFVFFlagBits.IS_FINAL) !== 0,
    isDenoised: (raw & RFVFFlagBits.IS_DENOISED) !== 0,
    hasAlpha: (raw & RFVFFlagBits.HAS_ALPHA) !== 0,
    isDisplayReferred: (raw & RFVFFlagBits.IS_DISPLAY_REFERRED) !== 0,
  };
}

export function encodeRFVFFlags(
  flags?: Partial<Omit<RFVFFlags, 'raw'>> & { raw?: number },
): number {
  if (!flags) {
    return 0;
  }
  let raw = flags.raw ?? 0;
  validateFlags(raw);
  if (flags.isFinal !== undefined) {
    raw = flags.isFinal ? raw | RFVFFlagBits.IS_FINAL : raw & ~RFVFFlagBits.IS_FINAL;
  }
  if (flags.isDenoised !== undefined) {
    raw = flags.isDenoised ? raw | RFVFFlagBits.IS_DENOISED : raw & ~RFVFFlagBits.IS_DENOISED;
  }
  if (flags.hasAlpha !== undefined) {
    raw = flags.hasAlpha ? raw | RFVFFlagBits.HAS_ALPHA : raw & ~RFVFFlagBits.HAS_ALPHA;
  }
  if (flags.isDisplayReferred !== undefined) {
    raw = flags.isDisplayReferred
      ? raw | RFVFFlagBits.IS_DISPLAY_REFERRED
      : raw & ~RFVFFlagBits.IS_DISPLAY_REFERRED;
  }
  return raw & 0xff;
}

/**
 * Parses a 36-byte big-endian RFVF binary frame from an ArrayBuffer or TypedArray view.
 */
export function parseRFVFFrame(input: ArrayBuffer | ArrayBufferView): RFVFFrame {
  const bytes =
    input instanceof ArrayBuffer
      ? new Uint8Array(input)
      : new Uint8Array(input.buffer, input.byteOffset, input.byteLength);

  if (bytes.byteLength < RFVF_HEADER_SIZE) {
    throw new RFVFParseError(
      'SHORT_BUFFER',
      `RFVF frame too short: ${bytes.byteLength} < ${RFVF_HEADER_SIZE} bytes`,
    );
  }

  const isTile =
    bytes[0] === RFVT_MAGIC_BYTES[0] &&
    bytes[1] === RFVT_MAGIC_BYTES[1] &&
    bytes[2] === RFVT_MAGIC_BYTES[2] &&
    bytes[3] === RFVT_MAGIC_BYTES[3];
  if (!isTile) {
    for (let i = 0; i < 4; i++) {
      if (bytes[i] !== RFVF_MAGIC_BYTES[i]) {
        const actual = String.fromCharCode(bytes[0], bytes[1], bytes[2], bytes[3]);
        throw new RFVFParseError('INVALID_MAGIC', `Invalid RFVF magic: "${actual}"`);
      }
    }
  }
  const headerSize = isTile ? RFVT_HEADER_SIZE : RFVF_HEADER_SIZE;
  if (bytes.byteLength < headerSize) {
    throw new RFVFParseError(
      'SHORT_BUFFER',
      `RFVF frame too short: ${bytes.byteLength} < ${headerSize} bytes`,
    );
  }

  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const version = view.getUint8(4);
  if (version !== RFVF_VERSION) {
    throw new RFVFParseError(
      'UNSUPPORTED_VERSION',
      `Unsupported RFVF version: 0x${version.toString(16).padStart(2, '0')}`,
    );
  }

  const codec = view.getUint8(5);
  if (!isValidRFVFCodec(codec)) {
    throw new RFVFParseError(
      'UNSUPPORTED_CODEC',
      `Unsupported RFVF codec: 0x${codec.toString(16).padStart(2, '0')}`,
    );
  }

  const payloadLen = bytes.byteLength - headerSize;
  if (payloadLen > RFVF_MAX_PAYLOAD_BYTES) {
    throw new RFVFParseError(
      'PAYLOAD_TOO_LARGE',
      `RFVF payload exceeds ${RFVF_MAX_PAYLOAD_BYTES} bytes (${payloadLen})`,
    );
  }

  const flags = decodeRFVFFlags(view.getUint8(6));
  const reserved = view.getUint8(7);
  if (reserved !== 0) {
    throw new RFVFParseError('INVALID_HEADER_FIELD', 'RFVF reserved byte must be zero');
  }
  const epoch = view.getUint32(8, false);
  const rev = view.getBigUint64(12, false);
  const samplesDone = view.getUint32(20, false);
  const samplesTarget = view.getUint32(24, false);
  const width = view.getUint16(28, false);
  const height = view.getUint16(30, false);
  const elapsedMs = view.getUint32(32, false);

  let tile: RFVTTileInfo | undefined;
  if (isTile) {
    const tileId = view.getUint16(36, false);
    const totalTiles = view.getUint16(38, false);
    const x = view.getUint16(40, false);
    const y = view.getUint16(42, false);
    const canvasW = view.getUint16(44, false);
    const canvasH = view.getUint16(46, false);
    const workerSlot = view.getUint8(48);
    tile = { tileId, totalTiles, x, y, canvasW, canvasH, workerSlot };
  }

  const payload = bytes.slice(headerSize);

  return {
    version,
    codec,
    codecName: CODEC_NAME_BY_CODE[codec],
    flags,
    reserved,
    epoch,
    rev,
    samplesDone,
    samplesTarget,
    width,
    height,
    elapsedMs,
    payload,
    tile,
  };
}

const UINT32_MAX = 0xffffffff;
const UINT16_MAX = 0xffff;
const UINT64_MAX = 0xffffffffffffffffn;

/**
 * Serializes an RFVF header + payload into a big-endian ArrayBuffer.
 */
export function encodeRFVFFrame(header: RFVFEncodeHeader, payload: Uint8Array): ArrayBuffer {
  const version = header.version ?? RFVF_VERSION;
  if (version !== RFVF_VERSION) {
    throw new RFVFParseError('UNSUPPORTED_VERSION', `Unsupported RFVF version: ${version}`);
  }
  if (!isValidRFVFCodec(header.codec)) {
    throw new RFVFParseError('UNSUPPORTED_CODEC', `Unsupported RFVF codec: ${header.codec}`);
  }
  if (payload.byteLength > RFVF_MAX_PAYLOAD_BYTES) {
    throw new RFVFParseError(
      'PAYLOAD_TOO_LARGE',
      `Payload exceeds max size (${payload.byteLength})`,
    );
  }
  if (
    (header.reserved ?? 0) !== 0 ||
    !Number.isInteger(header.epoch) ||
    header.epoch < 0 ||
    header.epoch > UINT32_MAX ||
    header.rev < 0n ||
    header.rev > UINT64_MAX ||
    !Number.isInteger(header.samplesDone) ||
    header.samplesDone < 0 ||
    header.samplesDone > UINT32_MAX ||
    !Number.isInteger(header.samplesTarget) ||
    header.samplesTarget < 0 ||
    header.samplesTarget > UINT32_MAX ||
    !Number.isInteger(header.width) ||
    header.width < 0 ||
    header.width > UINT16_MAX ||
    !Number.isInteger(header.height) ||
    header.height < 0 ||
    header.height > UINT16_MAX ||
    !Number.isInteger(header.elapsedMs) ||
    header.elapsedMs < 0 ||
    header.elapsedMs > UINT32_MAX
  ) {
    throw new RFVFParseError('INVALID_HEADER_FIELD', 'Header numeric field out of unsigned bounds');
  }

  const out = new ArrayBuffer(RFVF_HEADER_SIZE + payload.byteLength);
  const bytes = new Uint8Array(out);
  const view = new DataView(out);

  bytes[0] = RFVF_MAGIC_BYTES[0];
  bytes[1] = RFVF_MAGIC_BYTES[1];
  bytes[2] = RFVF_MAGIC_BYTES[2];
  bytes[3] = RFVF_MAGIC_BYTES[3];
  view.setUint8(4, version);
  view.setUint8(5, header.codec);
  view.setUint8(6, encodeRFVFFlags(header.flags));
  view.setUint8(7, 0);
  view.setUint32(8, header.epoch, false);
  view.setBigUint64(12, header.rev, false);
  view.setUint32(20, header.samplesDone, false);
  view.setUint32(24, header.samplesTarget, false);
  view.setUint16(28, header.width, false);
  view.setUint16(30, header.height, false);
  view.setUint32(32, header.elapsedMs, false);
  bytes.set(payload, RFVF_HEADER_SIZE);

  return out;
}

/**
 * Monotonic (epoch, rev) revision filter for Live Viewport frames.
 * - Drops any frame from an older epoch.
 * - Always accepts frames from a newer epoch (e.g. post-RESYNC / RESTART).
 * - Within the same epoch, drops any frame with rev < currentRev.
 * - Within the same epoch and same rev, accepts progressive sample refinements
 *   (and optionally rejects regressed samplesDone if currentSamplesDone is provided).
 */
export function shouldAcceptFrame(
  currentEpoch: number,
  currentRev: bigint,
  incoming: Pick<RFVFFrame, 'epoch' | 'rev'> & { samplesDone?: number },
  currentSamplesDone?: number,
): boolean {
  if (incoming.epoch < currentEpoch) {
    return false;
  }
  if (incoming.epoch > currentEpoch) {
    return true;
  }
  if (incoming.rev < currentRev) {
    return false;
  }
  if (incoming.rev > currentRev) {
    return true;
  }
  if (
    currentSamplesDone !== undefined &&
    incoming.samplesDone !== undefined &&
    incoming.samplesDone < currentSamplesDone
  ) {
    return false;
  }
  return true;
}
