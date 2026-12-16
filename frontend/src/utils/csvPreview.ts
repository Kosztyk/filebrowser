import { parse } from "csv-parse/browser/esm/sync";

// Byte limits alone do not bound the number of cells rendered in the browser.
export function csvPreview(content: string, delimiter: string[]) {
  let total = 0;
  let truncated = false;
  const rows: string[][] = [];
  try {
    parse(content, {
      delimiter,
      skip_empty_lines: true,
      relax_column_count: true,
      max_record_size: 256 * 1024,
      cast(value, context) {
        if (context.index >= 256)
          throw new Error(
            "CSV exceeds the 256-column preview limit. Download the file to view all columns."
          );
        return value;
      },
      on_record(row: string[]) {
        total += row.length;
        if (rows.length >= 2001 || total > 20_000) {
          truncated = true;
          throw new Error("Preview complete");
        }
        rows.push(row);
        return null;
      },
    });
  } catch (error) {
    if (!truncated) throw error;
  }
  return { headers: rows.shift() ?? [], rows, truncated };
}
