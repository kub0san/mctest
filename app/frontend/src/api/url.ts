// URL helpers shared by the HTTP client and the WebSocket layer. Credentials
// never belong in a URL: they travel in headers or in the socket's first frame.

/** Query values a route may carry; undefined/null entries are dropped. */
export type Query = Record<string, string | number | boolean | undefined | null>;

const API_PREFIX = "/api/v1";

/** apiURL joins baseURL, the /api/v1 prefix, a path and its query. */
export function apiURL(baseURL: string, path: string, query?: Query): string {
  const url = new URL(API_PREFIX + path, baseURL.replace(/\/+$/, "") + "/");
  for (const [key, value] of Object.entries(query ?? {})) {
    if (value !== undefined && value !== null) url.searchParams.set(key, String(value));
  }
  return url.toString();
}

/** wsURL is apiURL with the ws(s) scheme and an optional event cursor. */
export function wsURL(baseURL: string, path: string, cursor?: number): string {
  const url = new URL(apiURL(baseURL, path, cursor === undefined ? undefined : { cursor }));
  url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
  return url.toString();
}

/** assertNoSecretInURL is the client-side guard for the ticket flow. */
export function assertNoSecretInURL(url: string, ...secrets: string[]): void {
  for (const secret of secrets) {
    if (secret && url.includes(secret)) {
      throw new Error("credential leaked into the WebSocket URL");
    }
  }
}
