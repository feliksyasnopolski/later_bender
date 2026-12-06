import { lookup } from "node:dns";
import { Agent } from "undici";
import ipaddr from "ipaddr.js";
import { htmlToMarkdown } from "mdream";

const MAX_HTML_BYTES = 5 * 1024 * 1024;
export const MAX_MARKDOWN_CHARS = 100_000;
const TIMEOUT_MS = 15_000;
const MAX_REDIRECTS = 5;

export class WebpageError extends Error {
  constructor(
    readonly code:
      | "invalid_url"
      | "unsafe_url"
      | "fetch_failed"
      | "http_error"
      | "not_html"
      | "too_large"
      | "timeout",
    message: string,
  ) {
    super(message);
  }
}

function isPublicAddress(address: string): boolean {
  try {
    let parsed = ipaddr.parse(address);
    if (parsed.kind() === "ipv6") {
      const ipv6 = parsed as ipaddr.IPv6;
      if (ipv6.isIPv4MappedAddress()) parsed = ipv6.toIPv4Address();
    }
    return parsed.range() === "unicast";
  } catch {
    return false;
  }
}

function validateUrl(value: string): URL {
  let url: URL;
  try {
    url = new URL(value);
  } catch {
    throw new WebpageError(
      "invalid_url",
      "Provide a valid absolute HTTP(S) URL",
    );
  }
  if (
    !["http:", "https:"].includes(url.protocol) ||
    url.username ||
    url.password
  )
    throw new WebpageError(
      "unsafe_url",
      "Only public HTTP(S) URLs without embedded credentials are allowed",
    );
  const host = url.hostname.replace(/^\[|\]$/g, "");
  if (ipaddr.isValid(host)) {
    if (!isPublicAddress(host))
      throw new WebpageError(
        "unsafe_url",
        "URL resolves to a non-public address",
      );
  } else if (
    host === "localhost" ||
    host.endsWith(".localhost") ||
    host.endsWith(".local")
  ) {
    throw new WebpageError(
      "unsafe_url",
      "Local network destinations are not allowed",
    );
  }
  return url;
}

const safeAgent = new Agent({
  connect: {
    lookup: ((
      hostname: string,
      options: { all?: boolean },
      callback: (...args: any[]) => void,
    ) => {
      lookup(hostname, { all: true }, (error, addresses) => {
        if (error) return callback(error);
        if (
          !addresses.length ||
          addresses.some(({ address }) => !isPublicAddress(address))
        ) {
          const denied = Object.assign(new Error("Non-public DNS result"), {
            code: "EACCES",
          });
          return callback(denied);
        }
        if (options.all) return callback(null, addresses);
        const selected = addresses[0]!;
        return callback(null, selected.address, selected.family);
      });
    }) as never,
  },
  connectTimeout: TIMEOUT_MS,
  headersTimeout: TIMEOUT_MS,
  bodyTimeout: TIMEOUT_MS,
});

async function readBounded(
  response: Response,
  maxBytes: number,
): Promise<string> {
  if (!response.body) return "";
  const reader = response.body.getReader();
  const chunks: Uint8Array[] = [];
  let size = 0;
  try {
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.byteLength;
      if (size > maxBytes) {
        await reader.cancel();
        throw new WebpageError(
          "too_large",
          `Page HTML exceeds the ${maxBytes} byte limit`,
        );
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const bytes = new Uint8Array(size);
  let offset = 0;
  for (const chunk of chunks) {
    bytes.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return new TextDecoder("utf-8", { fatal: false }).decode(bytes);
}

export interface WebpageResult extends Record<string, unknown> {
  source_url: string;
  final_url: string;
  http_status: number;
  markdown: string;
  markdown_chars: number;
  truncated: boolean;
}

export async function retrieveWebpage(
  input: string,
  request: typeof fetch = fetch,
  convert: typeof htmlToMarkdown = htmlToMarkdown,
): Promise<WebpageResult> {
  const sourceUrl = validateUrl(input);
  const signal = AbortSignal.timeout(TIMEOUT_MS);
  let current = sourceUrl;
  let response: Response | undefined;
  try {
    for (let redirects = 0; ; redirects++) {
      validateUrl(current.href);
      response = await request(current, {
        redirect: "manual",
        signal,
        headers: { Accept: "text/html,application/xhtml+xml" },
        dispatcher: safeAgent,
      } as RequestInit);
      if (![301, 302, 303, 307, 308].includes(response.status)) break;
      const location = response.headers.get("location");
      if (!location)
        throw new WebpageError(
          "fetch_failed",
          "Redirect response has no Location header",
        );
      if (redirects >= MAX_REDIRECTS)
        throw new WebpageError("fetch_failed", "Too many redirects");
      const next = new URL(location, current);
      validateUrl(next.href);
      await response.body?.cancel();
      current = next;
    }
    if (!response.ok)
      throw new WebpageError(
        "http_error",
        `Page returned HTTP ${response.status}`,
      );
    const type = response.headers
      .get("content-type")
      ?.split(";")[0]
      ?.trim()
      .toLowerCase();
    if (type !== "text/html" && type !== "application/xhtml+xml")
      throw new WebpageError("not_html", "URL did not return an HTML page");
    const html = await readBounded(response, MAX_HTML_BYTES);
    const markdown = convert(html, { origin: current.origin, minimal: true });
    const bounded = markdown.slice(0, MAX_MARKDOWN_CHARS);
    return {
      source_url: sourceUrl.href,
      final_url: current.href,
      http_status: response.status,
      markdown: bounded,
      markdown_chars: markdown.length,
      truncated: markdown.length > MAX_MARKDOWN_CHARS,
    };
  } catch (error) {
    if (error instanceof WebpageError) throw error;
    if (
      signal.aborted ||
      (error instanceof Error && error.name === "TimeoutError")
    )
      throw new WebpageError(
        "timeout",
        `Page retrieval timed out after ${TIMEOUT_MS} ms`,
      );
    throw new WebpageError(
      "fetch_failed",
      "Could not retrieve the public webpage",
    );
  }
}
