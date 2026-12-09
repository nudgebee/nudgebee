/**
 * Upload-format helpers for the knowledge base creation form.
 *
 * A .txt file is read as text and capped by character count; a .pdf is read as
 * bytes and shipped base64, because its figures have to reach the server intact
 * for a vision model to read them. Keeping the distinction here — rather than
 * inline in the form — is what makes it testable without mounting the modal.
 */

export const KB_FORMAT_TEXT = 'text';
export const KB_FORMAT_PDF = 'pdf';

/** Matches the server-side stored-payload guard once base64 inflation is applied. */
export const MAX_UPLOAD_BYTES = 5 * 1024 * 1024;

/** Used until the server's limits arrive, and when they cannot be read; mirrors llm-server's defaults. */
export const DEFAULT_KB_LIMITS = { maxSizeBytes: 10 * 1024 * 1024, maxSkillSizeBytes: 64 * 1024, readBytes: 16384 };

/**
 * The server caps stored bytes, so text is measured as UTF-8 rather than by character count.
 * Counted in place: it runs on every keystroke, and a Blob or TextEncoder would copy the whole text each time.
 */
export const textBytes = (text: string | null | undefined): number => {
  if (!text) return 0;
  let size = 0;
  for (let i = 0; i < text.length; i++) {
    const code = text.charCodeAt(i);
    if (code < 0x80) size += 1;
    else if (code < 0x800) size += 2;
    else if (code >= 0xd800 && code <= 0xdbff && i + 1 < text.length && (text.charCodeAt(i + 1) & 0xfc00) === 0xdc00) {
      size += 4;
      i++;
    } else size += 3; // a lone surrogate is encoded as U+FFFD, 3 bytes
  }
  return size;
};

/** A PDF is stored base64-encoded, which inflates it by 4/3, so it must also fit the server cap after encoding. */
export const pdfUploadLimit = (maxSizeBytes: number): number => Math.min(MAX_UPLOAD_BYTES, Math.floor((maxSizeBytes * 3) / 4));

export const formatBytes = (bytes: number): string => {
  if (bytes >= 1024 * 1024) return `${Number((bytes / (1024 * 1024)).toFixed(1))} MB`;
  if (bytes >= 1024) return `${Number((bytes / 1024).toFixed(1))} KB`;
  return `${bytes} bytes`;
};

/**
 * A browser does not always report a MIME type (drag-and-drop from some file
 * managers gives an empty string), so the extension is a necessary fallback.
 */
export const isPdfFile = (file: File): boolean => file.type === 'application/pdf' || file.name.toLowerCase().endsWith('.pdf');

export const isTextFile = (file: File): boolean => file.type === 'text/plain' || file.name.toLowerCase().endsWith('.txt');

/**
 * Encode a file's bytes as base64.
 *
 * Chunked because String.fromCharCode takes its input as arguments: spreading a
 * multi-megabyte buffer in one call overflows the argument limit and throws on
 * exactly the large PDFs this feature exists for.
 */
export const arrayBufferToBase64 = (buffer: ArrayBuffer): string => {
  const bytes = new Uint8Array(buffer);
  const chunkSize = 0x8000;
  let binary = '';
  for (let i = 0; i < bytes.length; i += chunkSize) {
    binary += String.fromCharCode.apply(null, Array.from(bytes.subarray(i, i + chunkSize)));
  }
  return btoa(binary);
};
