import assert from "node:assert/strict";
import test from "node:test";
import { documentMessage, inboundMedia } from "../src/media.js";

test("media bridge only accepts bounded base64 document bytes", () => {
  const data = Buffer.from("fixture-media");
  assert.deepEqual(documentMessage({
    data_base64: data.toString("base64"), filename: "../unsafe.txt", mime: "text/plain; charset=utf-8", caption: "caption",
  }), { document: data, fileName: ".._unsafe.txt", mimetype: "text/plain", caption: "caption" });
  for (const data_base64 of [{ url: "https://example.test/file" }, "not base64", Buffer.alloc(1024 * 1024 + 1).toString("base64")]) {
    assert.throws(() => documentMessage({ data_base64 }), /invalid document bytes/);
  }
});

test("inbound bridge sends a media descriptor, never fetching inside Node", () => {
  const part = { directPath: "/v/t62/fixture.enc", mediaKey: Buffer.alloc(32, 1), fileName: "fixture.txt" };
  assert.deepEqual(inboundMedia({ documentWithCaptionMessage: { message: { documentMessage: part } } }), {
    direct_path: part.directPath, key: part.mediaKey.toString("base64"), type: "document", name: part.fileName,
  });
  assert.equal(inboundMedia({ viewOnceMessage: { message: { imageMessage: part } } }), undefined);
  assert.equal(inboundMedia({ ephemeralMessage: { message: { imageMessage: part } } }), undefined);
  assert.equal(inboundMedia({ imageMessage: { ...part, viewOnce: true } }), undefined);
});
