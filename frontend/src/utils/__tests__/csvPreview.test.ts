import { describe, expect, it } from "vitest";
import { csvPreview } from "@/utils/csvPreview";

describe("bounded CSV rendering", () => {
  it("supports multiline fields and blank files", () => {
    expect(csvPreview('a,b\n1,"first\nsecond"', [","])).toEqual({
      headers: ["a", "b"],
      rows: [["1", "first\nsecond"]],
      truncated: false,
    });
    expect(csvPreview("", [";"]).headers).toEqual([]);
  });
  it("retains complete rows and reports both row and cell truncation", () => {
    const byRows = csvPreview("a\n".repeat(2002), [","]);
    expect(byRows.rows).toHaveLength(2000);
    expect(byRows.truncated).toBe(true);
    const byCells = csvPreview(",".repeat(199).concat("x\n").repeat(101), [
      ",",
    ]);
    expect(byCells.rows).toHaveLength(99);
    expect(byCells.truncated).toBe(true);
  });
  it("stops oversized records and excessively wide rows before rendering", () => {
    expect(() => csvPreview(",".repeat(256) + "x", [","])).toThrow(
      /256-column/
    );
    expect(() => csvPreview("x".repeat(256 * 1024 + 2), [","])).toThrow();
  });
});
