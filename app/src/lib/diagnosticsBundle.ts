// Packages a diagnostics bundle in the browser: one JSON file per section plus
// manifest.json, in a tar.gz, encrypted to the support public key with age.
// nbctl writes the same layout, so support opens both the same way:
//   age -d -i support.key bundle.tar.gz.age | tar xz

export interface BundleFile {
  name: string;
  content: string;
}

const encoder = new TextEncoder();
const BLOCK = 512;

function writeString(buf: Uint8Array, offset: number, length: number, value: string) {
  const bytes = encoder.encode(value);
  buf.set(bytes.subarray(0, length), offset);
}

function writeOctal(buf: Uint8Array, offset: number, length: number, value: number) {
  // length-1 octal digits, NUL terminated (ustar).
  writeString(buf, offset, length - 1, value.toString(8).padStart(length - 1, '0'));
}

function tarHeader(name: string, size: number, mtime: number): Uint8Array {
  if (encoder.encode(name).length > 100) throw new Error(`file name too long for tar: ${name}`);
  const h = new Uint8Array(BLOCK);
  writeString(h, 0, 100, name);
  writeOctal(h, 100, 8, 0o644);
  writeOctal(h, 108, 8, 0);
  writeOctal(h, 116, 8, 0);
  writeOctal(h, 124, 12, size);
  writeOctal(h, 136, 12, mtime);
  h.fill(0x20, 148, 156); // checksum field counts as spaces
  h[156] = 0x30; // '0' regular file
  writeString(h, 257, 6, 'ustar');
  writeString(h, 263, 2, '00');
  let sum = 0;
  for (const b of h) sum += b;
  writeString(h, 148, 7, sum.toString(8).padStart(6, '0') + '\0');
  return h;
}

/** buildTar returns an uncompressed ustar archive of the given files. */
export function buildTar(files: BundleFile[], mtime = Math.floor(Date.now() / 1000)): Uint8Array<ArrayBuffer> {
  const parts: Uint8Array[] = [];
  for (const f of files) {
    const data = encoder.encode(f.content);
    parts.push(tarHeader(f.name, data.length, mtime));
    parts.push(data);
    const pad = (BLOCK - (data.length % BLOCK)) % BLOCK;
    if (pad) parts.push(new Uint8Array(pad));
  }
  parts.push(new Uint8Array(BLOCK * 2)); // end-of-archive marker
  const total = parts.reduce((n, p) => n + p.length, 0);
  const out = new Uint8Array(total);
  let off = 0;
  for (const p of parts) {
    out.set(p, off);
    off += p.length;
  }
  return out;
}

async function gzip(data: Uint8Array<ArrayBuffer>): Promise<Uint8Array<ArrayBuffer>> {
  const stream = new Blob([data]).stream().pipeThrough(new CompressionStream('gzip'));
  return new Uint8Array(await new Response(stream).arrayBuffer());
}

export interface PackagedBundle {
  blob: Blob;
  fileName: string;
  encrypted: boolean;
}

/**
 * packageBundle tars, gzips and (when a support key is configured) encrypts
 * the bundle. Without a key it returns a plain tar.gz; the page warns first.
 */
export async function packageBundle(files: BundleFile[], supportPublicKey: string, stamp: string): Promise<PackagedBundle> {
  const tgz = await gzip(buildTar(files));
  const base = `nudgebee-diagnostics-${stamp}.tar.gz`;
  const key = supportPublicKey.trim();
  if (!key) {
    return { blob: new Blob([tgz], { type: 'application/gzip' }), fileName: base, encrypted: false };
  }
  // Loaded on demand: only this page needs it.
  const { Encrypter } = await import('age-encryption');
  const e = new Encrypter();
  e.addRecipient(key);
  const ciphertext = await e.encrypt(tgz);
  return { blob: new Blob([new Uint8Array(ciphertext)], { type: 'application/octet-stream' }), fileName: `${base}.age`, encrypted: true };
}

/** saveBlob hands a generated file to the browser as a download. */
export function saveBlob(blob: Blob, fileName: string) {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = fileName;
  document.body.appendChild(a);
  a.click();
  a.remove();
  // Revoke after the click has been handled.
  setTimeout(() => URL.revokeObjectURL(url), 0);
}
