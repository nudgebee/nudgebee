/**
 * @jest-environment node
 */
import { buildTar } from '@lib/diagnosticsBundle';

const decoder = new TextDecoder();

function field(buf: Uint8Array, offset: number, length: number): string {
  return decoder.decode(buf.subarray(offset, offset + length)).replace(/\0.*$/s, '');
}

describe('buildTar', () => {
  it('writes ustar headers, padded data and the end marker', () => {
    const tar = buildTar(
      [
        { name: 'manifest.json', content: '{"a":1}' },
        { name: 'logs.json', content: 'x'.repeat(600) },
      ],
      1_700_000_000
    );

    // header + 1 data block, header + 2 data blocks, 2 end blocks
    expect(tar.length).toBe(512 * (2 + 3 + 2));

    expect(field(tar, 0, 100)).toBe('manifest.json');
    expect(parseInt(field(tar, 124, 12), 8)).toBe(7);
    expect(field(tar, 257, 6)).toBe('ustar');
    expect(decoder.decode(tar.subarray(512, 519))).toBe('{"a":1}');

    // checksum: sum of header bytes with the checksum field read as spaces
    const header = tar.slice(0, 512);
    const stored = parseInt(field(header, 148, 8), 8);
    header.fill(0x20, 148, 156);
    expect(stored).toBe(header.reduce((s, b) => s + b, 0));

    expect(field(tar, 1024, 100)).toBe('logs.json');
    expect(parseInt(field(tar, 1024 + 124, 12), 8)).toBe(600);
    expect(tar.subarray(tar.length - 1024).every((b) => b === 0)).toBe(true);
  });

  it('rejects names that do not fit a ustar header', () => {
    expect(() => buildTar([{ name: 'n'.repeat(101), content: '' }])).toThrow('too long');
  });
});
