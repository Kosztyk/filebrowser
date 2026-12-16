// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { downloadURL, fetchURL } from "@/api/utils";
import { ensureFreshToken, logout, parseToken, renew } from "@/utils/auth";

const m = vi.hoisted(() => ({
  auth: {
    jwt: "",
    logoutTimer: null,
    setUser: vi.fn(),
    setLogoutTimer: vi.fn(),
    clearUser() {
      this.jwt = "";
    },
  },
  fetch: vi.fn(),
}));
vi.mock("@/stores/auth", () => ({ useAuthStore: () => m.auth }));
vi.mock("@/utils/constants", () => ({
  baseURL: "/fb",
  authMethod: "json",
  noAuth: false,
  logoutPage: "/login",
}));
vi.mock("@/router", () => ({ default: { push: vi.fn() } }));

const token = (jti: string, ttl = 3600) =>
  [
    "header",
    btoa(
      JSON.stringify({
        jti,
        user: { id: 1 },
        exp: Math.floor(Date.now() / 1000) + ttl,
      })
    ).replace(/=+$/, ""),
    "signature",
  ].join(".");

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal("fetch", m.fetch.mockReset());
  history.replaceState(null, "", "/fb/files/");
  localStorage.clear();
  m.auth.jwt = "";
});
afterEach(() => {
  document.cookie = "auth=; Max-Age=0; Path=/fb/api/";
  document.cookie = "auth=; Max-Age=0; Path=/";
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

describe("browser sessions", () => {
  it("preserves encoded filenames and tokens in download URLs", () => {
    const single = new URL(
      downloadURL("/api/public/dl/hash", ["/a%23b%3F.txt"], null, "a+b&c")
    );
    expect(single.pathname).toBe("/fb/api/public/dl/hash/a%23b%3F.txt");
    expect(single.searchParams.get("token")).toBe("a+b&c");
    const multi = new URL(downloadURL("/api/raw", ["/a%2Cb", "/100%25"], null));
    expect(
      multi.searchParams.get("files")?.split(",").map(decodeURIComponent)
    ).toEqual(["/a,b", "/100%"]);
  });
  it("migrates only its root cookie and confines download cookies to this app's API", () => {
    const prior = token("first");
    localStorage.setItem("jwt", prior);
    document.cookie = `auth=${prior}; Path=/`;
    const current = token("second");
    parseToken(current);
    expect(document.cookie).not.toContain("auth=");
    history.replaceState(null, "", "/fb/api/raw/file");
    expect(document.cookie).toContain("auth=" + current);
    m.fetch.mockResolvedValue(new Response(""));
    logout();
    expect(document.cookie).not.toContain("auth=");
  });

  it("suppresses cookies and session headers on public share requests", async () => {
    parseToken(token("session"));
    m.fetch.mockResolvedValue(new Response("{}"));
    await fetchURL(
      "/api/public/share/test",
      { headers: { "X-SHARE-PASSWORD": "pw", "x-auth": "ignored" } },
      false
    );
    const options = m.fetch.mock.calls[0][1] as RequestInit;
    expect(options).toMatchObject({
      mode: "same-origin",
      credentials: "omit",
      redirect: "error",
    });
    const headers = new Headers(options.headers);
    expect(headers.get("X-Auth")).toBeNull();
    expect(headers.get("X-SHARE-PASSWORD")).toBe("pw");
  });

  it("only sends credentials to the local API", async () => {
    const current = token("session");
    parseToken(current);
    await expect(
      fetchURL("https://example.org/api/resources", {})
    ).rejects.toMatchObject({ status: 400 });
    await expect(fetchURL("/api/../files/test", {})).rejects.toMatchObject({
      status: 400,
    });
    expect(m.fetch).not.toHaveBeenCalled();
    m.fetch.mockResolvedValue(new Response("{}"));
    await fetchURL("/api/resources/", {});
    expect(new Headers(m.fetch.mock.calls[0][1].headers).get("X-Auth")).toBe(
      current
    );
  });

  it("coalesces renewal during simultaneous transfers", async () => {
    parseToken(token("same", 30));
    const updated = token("same");
    m.fetch.mockResolvedValue(new Response(updated));
    expect(await Promise.all([ensureFreshToken(), ensureFreshToken()])).toEqual(
      [updated, updated]
    );
    expect(m.fetch).toHaveBeenCalledOnce();
  });

  it("discards stale renewal responses and never clears another login", async () => {
    const prior = token("first"),
      fresh = token("second");
    parseToken(prior);
    m.fetch.mockResolvedValue(new Response(token("first", 999)));
    const task = renew(prior);
    localStorage.setItem("jwt", fresh);
    await task;
    expect(localStorage.getItem("jwt")).toBe(fresh);
    await expect(ensureFreshToken()).rejects.toMatchObject({ status: 401 });
    logout();
    expect(localStorage.getItem("jwt")).toBe(fresh);
  });

  it("keeps a resumable session through a temporary network outage", async () => {
    const current = token("session", 1);
    parseToken(current);
    m.fetch.mockRejectedValue(new Error("offline"));
    await vi.advanceTimersByTimeAsync(2000);
    expect(localStorage.getItem("jwt")).toBe(current);
    expect(m.auth.jwt).toBe(current);
  });
});
