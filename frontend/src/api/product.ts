import { fetchJSON, fetchURL, createURL } from "./utils";
export const productGet = <T = any>(path: string) =>
  fetchJSON<T>(`/api/${path}`);
export async function productSend<T = any>(
  path: string,
  body?: unknown,
  method: ApiMethod = "POST"
): Promise<T | undefined> {
  const response = await fetchURL(`/api/${path}`, {
    method,
    headers: { "Content-Type": "application/json" },
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  if (response.status === 204 || response.headers.get("Content-Length") === "0")
    return undefined;
  const text = await response.text();
  if (!text || /^2\d{2} [^\n]+\n?$/.test(text)) return undefined;
  return JSON.parse(text) as T;
}
export const productURL = (path: string, query: Record<string, string> = {}) =>
  createURL(`api/${path}`, query);
export const localDate = (value?: string) =>
  value && !value.startsWith("0001-") ? new Date(value).toLocaleString() : "—";
// HTML datetime-local uses the browser's wall clock, including DST on the expiry date.
export function localExpiry(days: number, now = new Date()) {
  const expiry = new Date(now.getTime() + days * 86_400_000);
  return new Date(expiry.getTime() - expiry.getTimezoneOffset() * 60_000)
    .toISOString()
    .slice(0, 16);
}
export const expectedHeader = (version: FileVersion) =>
  btoa(JSON.stringify(version));
