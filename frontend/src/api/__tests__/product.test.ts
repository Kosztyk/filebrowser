import { beforeEach, describe, it, expect, vi } from "vitest";
const mock = vi.hoisted(() => ({ fetch: vi.fn() }));
vi.mock("@/api/utils", () => ({
  fetchJSON: vi.fn(),
  fetchURL: mock.fetch,
  createURL: vi.fn(),
}));
import { productSend, localExpiry } from "../product";
describe("workspace mutation responses", () => {
  beforeEach(() => vi.clearAllMocks());
  it("round trips a local expiration time across time zones", () => {
    const start = new Date("2026-03-26T15:40:00Z");
    expect(new Date(localExpiry(7, start)).toISOString()).toBe(
      "2026-04-02T15:40:00.000Z"
    );
  });
  it("accepts successful text and empty acknowledgements", async () => {
    mock.fetch.mockResolvedValue(
      new Response("200 OK\n", {
        status: 200,
        headers: { "Content-Type": "text/plain" },
      })
    );
    await expect(
      productSend("marks", { path: "/one" }, "PUT")
    ).resolves.toBeUndefined();
    mock.fetch.mockResolvedValue(new Response(null, { status: 204 }));
    await expect(
      productSend("tokens/id", undefined, "DELETE")
    ).resolves.toBeUndefined();
  });
  it("returns structured JSON and rejects malformed JSON", async () => {
    mock.fetch.mockResolvedValue(Response.json({ id: "job" }));
    await expect(productSend("downloads", {})).resolves.toEqual({ id: "job" });
    mock.fetch.mockResolvedValue(
      new Response('{"id":"queued"}', { status: 202 })
    );
    await expect(productSend("catalog", {})).resolves.toEqual({ id: "queued" });
    mock.fetch.mockResolvedValue(
      new Response("broken", {
        headers: { "Content-Type": "application/json" },
      })
    );
    await expect(productSend("downloads", {})).rejects.toThrow();
  });
});
