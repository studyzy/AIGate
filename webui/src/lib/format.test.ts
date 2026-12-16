import { describe, expect, it } from "vitest";

import { formatNanos } from "./format";

describe("formatNanos", () => {
  it("renders nanos strings with at most nine decimals and at least two", () => {
    expect(formatNanos("0", "USD")).toBe("$0.00");
    expect(formatNanos("2000", "CNY")).toBe("¥0.000002");
    expect(formatNanos("1000000000", "USD")).toBe("$1.00");
    expect(formatNanos("1500000000", "USD")).toBe("$1.50");
    expect(formatNanos("123456789", "USD")).toBe("$0.123456789");
  });

  it("prefixes known currencies and keeps the sign", () => {
    expect(formatNanos("7100000000", "CNY")).toBe("¥7.10");
    expect(formatNanos("1000000000", "cad")).toBe("C$1.00");
    expect(formatNanos("-20000000", "USD")).toBe("-$0.02");
  });

  it("falls back to the ISO code for unknown currencies", () => {
    expect(formatNanos("1000000000", "XYZ")).toBe("1.00 XYZ");
    expect(formatNanos("1000000000", "")).toBe("1.00");
  });
});