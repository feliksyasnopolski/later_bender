import assert from "node:assert/strict";
import test from "node:test";
import {
  MAX_MARKDOWN_CHARS,
  retrieveWebpage,
  WebpageError,
} from "../src/webpage.js";

const htmlResponse = (html: string, status = 200) =>
  new Response(html, {
    status,
    headers: { "content-type": "text/html; charset=utf-8" },
  });

test("converts an article and reports source and final response metadata", async () => {
  const result = await retrieveWebpage(
    "https://example.com/article",
    async () =>
      htmlResponse(
        "<article><h1>Useful article</h1><p>Readable <strong>content</strong>.</p></article>",
      ),
  );
  assert.equal(result.source_url, "https://example.com/article");
  assert.equal(result.final_url, "https://example.com/article");
  assert.equal(result.http_status, 200);
  assert.match(result.markdown, /# Useful article/);
  assert.match(result.markdown, /Readable \*\*content\*\*/);
  assert.equal(result.truncated, false);
});

test("validates every redirect destination before issuing another request", async () => {
  let calls = 0;
  await assert.rejects(
    retrieveWebpage("https://example.com/start", async () => {
      calls++;
      return new Response(null, {
        status: 302,
        headers: { location: "http://127.0.0.1/admin" },
      });
    }),
    (error: unknown) =>
      error instanceof WebpageError && error.code === "unsafe_url",
  );
  assert.equal(calls, 1);
  await assert.rejects(
    retrieveWebpage("http://[::1]/"),
    (error: unknown) =>
      error instanceof WebpageError && error.code === "unsafe_url",
  );
});

test("follows a public redirect and reports its final URL and status", async () => {
  let calls = 0;
  const result = await retrieveWebpage(
    "https://example.com/start",
    async () => {
      calls++;
      if (calls === 1)
        return new Response(null, {
          status: 301,
          headers: { location: "/article" },
        });
      return htmlResponse("<h1>Redirected</h1>");
    },
  );
  assert.equal(calls, 2);
  assert.equal(result.source_url, "https://example.com/start");
  assert.equal(result.final_url, "https://example.com/article");
  assert.equal(result.http_status, 200);
});

test("rejects unsuccessful and non-HTML responses explicitly", async () => {
  await assert.rejects(
    retrieveWebpage(
      "https://example.com/404",
      async () => new Response("missing", { status: 404 }),
    ),
    (error: unknown) =>
      error instanceof WebpageError && error.code === "http_error",
  );
  await assert.rejects(
    retrieveWebpage(
      "https://example.com/file",
      async () =>
        new Response("data", {
          headers: { "content-type": "application/json" },
        }),
    ),
    (error: unknown) =>
      error instanceof WebpageError && error.code === "not_html",
  );
});

test("surfaces timeout and bounds rendered Markdown with explicit metadata", async () => {
  await assert.rejects(
    retrieveWebpage("https://example.com/slow", async () => {
      throw new DOMException("Timed out", "TimeoutError");
    }),
    (error: unknown) =>
      error instanceof WebpageError && error.code === "timeout",
  );
  const result = await retrieveWebpage(
    "https://example.com/long",
    async () => htmlResponse("<p>small</p>"),
    () => "x".repeat(MAX_MARKDOWN_CHARS + 10),
  );
  assert.equal(result.markdown.length, MAX_MARKDOWN_CHARS);
  assert.equal(result.markdown_chars, MAX_MARKDOWN_CHARS + 10);
  assert.equal(result.truncated, true);
});
