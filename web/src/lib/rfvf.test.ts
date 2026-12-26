// SPDX-License-Identifier: Apache-2.0
import { describe, expect, it } from 'vitest';
import {
  encodeRFVFFrame,
  parseRFVFFrame,
  RFVF_HEADER_SIZE,
  RFVF_VERSION,
  RFVFCodec,
  RFVFFlagBits,
  RFVFParseError,
  shouldAcceptFrame,
} from './rfvf';

describe('RFVF 36-byte big-endian binary frame protocol', () => {
  it('encodes and parses a full 36-byte big-endian frame with large uint64 rev', () => {
    const payload = new TextEncoder().encode('RIFFxxxxWEBPVP8 fake-webp-payload');
    const largeRev = 0x0123456789abcdefn; // > Number.MAX_SAFE_INTEGER

    const buf = encodeRFVFFrame(
      {
        codec: RFVFCodec.WebP_SDR8,
        flags: {
          isFinal: true,
          isDenoised: true,
          hasAlpha: false,
          isDisplayReferred: true,
        },
        epoch: 7,
        rev: largeRev,
        samplesDone: 32,
        samplesTarget: 128,
        width: 1920,
        height: 1080,
        elapsedMs: 412,
      },
      payload,
    );

    expect(buf.byteLength).toBe(RFVF_HEADER_SIZE + payload.byteLength);

    // Verify exact raw wire bytes match internal/protocol/frame.go layout.
    const raw = new Uint8Array(buf);
    expect(String.fromCharCode(raw[0], raw[1], raw[2], raw[3])).toBe('RFVF');
    expect(raw[4]).toBe(RFVF_VERSION);
    expect(raw[5]).toBe(0x01);
    expect(raw[6]).toBe(
      RFVFFlagBits.IS_FINAL | RFVFFlagBits.IS_DENOISED | RFVFFlagBits.IS_DISPLAY_REFERRED,
    );
    expect(raw[7]).toBe(0x00);

    // Big-endian check for epoch=7 (0x00000007) at bytes 8..11
    expect([raw[8], raw[9], raw[10], raw[11]]).toEqual([0x00, 0x00, 0x00, 0x07]);
    // Big-endian check for rev=0x0123456789abcdef at bytes 12..19
    expect(Array.from(raw.slice(12, 20))).toEqual([
      0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef,
    ]);
    // Big-endian check for width=1920 (0x0780) and height=1080 (0x0438)
    expect([raw[28], raw[29]]).toEqual([0x07, 0x80]);
    expect([raw[30], raw[31]]).toEqual([0x04, 0x38]);

    const parsed = parseRFVFFrame(buf);
    expect(parsed.version).toBe(0x01);
    expect(parsed.codec).toBe(RFVFCodec.WebP_SDR8);
    expect(parsed.codecName).toBe('WebP_SDR8');
    expect(parsed.flags).toEqual({
      raw: 0x0b,
      isFinal: true,
      isDenoised: true,
      hasAlpha: false,
      isDisplayReferred: true,
    });
    expect(parsed.reserved).toBe(0);
    expect(parsed.epoch).toBe(7);
    expect(parsed.rev).toBe(largeRev);
    expect(parsed.samplesDone).toBe(32);
    expect(parsed.samplesTarget).toBe(128);
    expect(parsed.width).toBe(1920);
    expect(parsed.height).toBe(1080);
    expect(parsed.elapsedMs).toBe(412);
    expect(Array.from(parsed.payload)).toEqual(Array.from(payload));
  });

  it('supports all four documented codecs and non-zero TypedArray byteOffset', () => {
    const codecs = [
      [RFVFCodec.WebP_SDR8, 'WebP_SDR8'],
      [RFVFCodec.RGBA8_RAW, 'RGBA8_RAW'],
      [RFVFCodec.RGBA16F_ZSTD, 'RGBA16F_ZSTD'],
      [RFVFCodec.PNG_SDR8, 'PNG_SDR8'],
    ] as const;

    for (const [code, name] of codecs) {
      const payload = new Uint8Array([10, 20, 30, 40]);
      const encoded = new Uint8Array(
        encodeRFVFFrame(
          {
            codec: code,
            flags: { hasAlpha: true },
            epoch: 1,
            rev: 99n,
            samplesDone: 16,
            samplesTarget: 64,
            width: 640,
            height: 360,
            elapsedMs: 85,
          },
          payload,
        ),
      );
      // Wrap in a padded buffer with leading 5 garbage bytes
      const padded = new Uint8Array(encoded.byteLength + 9);
      padded.set([0xff, 0xee, 0xdd, 0xcc, 0xbb], 0);
      padded.set(encoded, 5);
      const view = padded.subarray(5, 5 + encoded.byteLength);

      const frame = parseRFVFFrame(view);
      expect(frame.codec).toBe(code);
      expect(frame.codecName).toBe(name);
      expect(frame.flags.hasAlpha).toBe(true);
      expect(frame.flags.isFinal).toBe(false);
      expect(Array.from(frame.payload)).toEqual([10, 20, 30, 40]);
    }
  });

  it('rejects short buffers, invalid magic, unsupported version, and unknown codec', () => {
    // Short buffers
    for (const len of [0, 4, 35]) {
      expect(() => parseRFVFFrame(new ArrayBuffer(len))).toThrowError(RFVFParseError);
      try {
        parseRFVFFrame(new ArrayBuffer(len));
      } catch (err) {
        expect((err as RFVFParseError).code).toBe('SHORT_BUFFER');
      }
    }

    // Invalid magic
    const badMagic = new Uint8Array(36);
    badMagic.set([0x58, 0x58, 0x58, 0x58, 0x01, 0x01], 0);
    try {
      parseRFVFFrame(badMagic);
      expect.unreachable('should throw on bad magic');
    } catch (err) {
      expect(err).toBeInstanceOf(RFVFParseError);
      expect((err as RFVFParseError).code).toBe('INVALID_MAGIC');
    }

    // Unsupported version
    const badVer = new Uint8Array(36);
    badVer.set([0x52, 0x46, 0x56, 0x46, 0x02, 0x01], 0);
    try {
      parseRFVFFrame(badVer);
      expect.unreachable('should throw on bad version');
    } catch (err) {
      expect((err as RFVFParseError).code).toBe('UNSUPPORTED_VERSION');
    }

    // Unsupported codec
    const badCodec = new Uint8Array(36);
    badCodec.set([0x52, 0x46, 0x56, 0x46, 0x01, 0x99], 0);
    try {
      parseRFVFFrame(badCodec);
      expect.unreachable('should throw on unknown codec');
    } catch (err) {
      expect((err as RFVFParseError).code).toBe('UNSUPPORTED_CODEC');
    }
  });

  it('enforces monotonic (epoch, uint64 rev) drop logic cleanly', () => {
    // Older epoch rejected even if rev is huge
    expect(shouldAcceptFrame(2, 10n, { epoch: 1, rev: 999999n })).toBe(false);

    // Newer epoch accepted even if rev resets to 1
    expect(shouldAcceptFrame(2, 500n, { epoch: 3, rev: 1n })).toBe(true);

    // Same epoch, older rev rejected (including >53-bit uint64 values)
    const bigRev = 0x1000000000000100n;
    expect(shouldAcceptFrame(2, bigRev, { epoch: 2, rev: bigRev - 1n })).toBe(false);
    expect(shouldAcceptFrame(2, bigRev, { epoch: 2, rev: bigRev + 1n })).toBe(true);

    // Same epoch and same rev accepted for progressive sample refinement
    expect(shouldAcceptFrame(2, 42n, { epoch: 2, rev: 42n, samplesDone: 64 }, 32)).toBe(true);
    expect(shouldAcceptFrame(2, 42n, { epoch: 2, rev: 42n })).toBe(true);

    // Same epoch, same rev, regressed samples rejected when currentSamplesDone tracked
    expect(shouldAcceptFrame(2, 42n, { epoch: 2, rev: 42n, samplesDone: 16 }, 32)).toBe(false);
  });

  it('matches exact Go internal/protocol TestBinaryFrameRoundTrip wire bytes', () => {
    // Wire vector matching internal/protocol/protocol_test.go TestBinaryFrameRoundTrip:
    // Epoch=7, Rev=42, SamplesDone=32, SamplesTarget=128, Width=1920, Height=1080, ElapsedMS=412
    const goHeaderBytes = new Uint8Array([
      0x52, 0x46, 0x56, 0x46, // "RFVF"
      0x01, // Version 0x01
      0x01, // Codec WebP_SDR8
      0x0b, // Flags: Final(1) | Denoised(2) | DisplayReferred(8)
      0x00, // Reserved
      0x00, 0x00, 0x00, 0x07, // Epoch 7
      0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x2a, // Rev 42
      0x00, 0x00, 0x00, 0x20, // SamplesDone 32
      0x00, 0x00, 0x00, 0x80, // SamplesTarget 128
      0x07, 0x80, // Width 1920
      0x04, 0x38, // Height 1080
      0x00, 0x00, 0x01, 0x9c, // ElapsedMS 412
    ]);
    const payload = new TextEncoder().encode('RIFFxxxxWEBPVP8 fake-webp-payload');
    const combined = new Uint8Array(goHeaderBytes.length + payload.length);
    combined.set(goHeaderBytes, 0);
    combined.set(payload, goHeaderBytes.length);

    const decoded = parseRFVFFrame(combined.buffer);
    expect(decoded.epoch).toBe(7);
    expect(decoded.rev).toBe(42n);
    expect(decoded.samplesDone).toBe(32);
    expect(decoded.samplesTarget).toBe(128);
    expect(decoded.width).toBe(1920);
    expect(decoded.height).toBe(1080);
    expect(decoded.elapsedMs).toBe(412);
    expect(decoded.flags.isFinal).toBe(true);
    expect(decoded.flags.isDenoised).toBe(true);
    expect(decoded.flags.hasAlpha).toBe(false);
    expect(decoded.flags.isDisplayReferred).toBe(true);

    const reEncoded = new Uint8Array(
      encodeRFVFFrame(
        {
          codec: decoded.codec,
          flags: decoded.flags,
          epoch: decoded.epoch,
          rev: decoded.rev,
          samplesDone: decoded.samplesDone,
          samplesTarget: decoded.samplesTarget,
          width: decoded.width,
          height: decoded.height,
          elapsedMs: decoded.elapsedMs,
        },
        decoded.payload,
      ),
    );
    expect(Array.from(reEncoded)).toEqual(Array.from(combined));
  });
});

describe('RFVF reserved fields', () => {
  const header = {
    codec: RFVFCodec.PNG_SDR8, epoch: 1, rev: 1n, samplesDone: 1,
    samplesTarget: 1, width: 1, height: 1, elapsedMs: 1,
  };
  it.each([[6, 0x10], [6, 0xff], [7, 1]])('rejects byte %i with value %i', (offset, value) => {
    const frame = new Uint8Array(encodeRFVFFrame(header, new Uint8Array(1)));
    frame[offset] = value;
    expect(() => parseRFVFFrame(frame)).toThrow(RFVFParseError);
    const invalid = offset === 6 ? { flags: { raw: value } } : { reserved: value };
    expect(() => encodeRFVFFrame({ ...header, ...invalid }, new Uint8Array(1))).toThrow(RFVFParseError);
  });
});
