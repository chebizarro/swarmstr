// The bridge only accepts bytes for documents: Baileys must not dereference a
// caller-supplied file path or URL.
export function documentMessage(input) {
  const encoded = input.data_base64;
  if (typeof encoded !== "string" || encoded.length > 4 * Math.ceil((1024 * 1024) / 3)) {
    throw new Error("invalid document bytes");
  }
  const document = Buffer.from(encoded, "base64");
  if (!document.length || document.length > 1024 * 1024 || document.toString("base64") !== encoded) {
    throw new Error("invalid document bytes");
  }
  const fileName = String(input.filename || "attachment").replace(/[\\/\x00-\x1f\x7f]/g, "_").slice(0, 255);
  const mime = String(input.mime || "").split(";")[0];
  const mimetype = /^[a-z0-9.+-]+\/[a-z0-9.+-]+$/i.test(mime) ? mime : "application/octet-stream";
  return { document, fileName, mimetype, caption: String(input.caption || "") };
}

// Do not stage ephemeral or view-once attachments. Only ordinary attachment
// descriptors cross the bridge; the Go daemon owns the network fetch.
export function inboundMedia(raw) {
  const message = raw?.documentWithCaptionMessage?.message || raw;
  for (const type of ["image", "video", "audio", "document", "sticker"]) {
    const part = message?.[type + "Message"];
    if (!part || part.viewOnce || !part.directPath || part.mediaKey?.length !== 32) continue;
    return {
      direct_path: part.directPath,
      key: Buffer.from(part.mediaKey).toString("base64"),
      type,
      name: String(part.fileName || "").slice(0, 255),
    };
  }
}
