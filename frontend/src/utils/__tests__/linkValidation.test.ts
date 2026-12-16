// @vitest-environment jsdom
import { describe, expect, it } from "vitest";
import { isWebLink, loginDestination, requestLink } from "@/utils/url";
describe("link validation", () => {
  it("limits integration links to absolute HTTP(S) without user info", () => {
    expect(isWebLink("https://example.org/share?token=a")).toBe(true);
    expect(isWebLink("http://intranet:9980/edit")).toBe(true);
    for (const invalid of [
      "//example.org",
      "data:text/html,test",
      "javascript:void(0)",
      "https://user@host/",
      "/link",
      {},
      null,
    ])
      expect(isWebLink(invalid)).toBe(false);
  });
  it("accepts only file request links in this installation", () => {
    const path = "/fb/request/" + "a".repeat(32) + "." + "b".repeat(64);
    expect(requestLink(path, "/fb")).toBe(location.origin + path);
    for (const invalid of [
      path + "?q=test",
      path + "/sub",
      path + "#hash",
      path.slice(3),
      "https://example.org" + path,
      "/fb/request/missing",
    ])
      expect(() => requestLink(invalid, "/fb")).toThrow();
  });
  it("keeps local navigation and filters after login", () => {
    expect(loginDestination("/files/abc?edit=true")).toBe(
      "/files/abc?edit=true"
    );
    expect(loginDestination("/workspace/transfers")).toBe(
      "/workspace/transfers"
    );
    for (const invalid of [
      "/api/login",
      "//external",
      "https://example.org",
      ["/files/file"],
    ])
      expect(loginDestination(invalid)).toBe("/files/");
  });
});
