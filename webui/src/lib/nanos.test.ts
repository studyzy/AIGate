import { describe, expect, it } from "vitest";
import { inputToNanos, nanosToInput } from "./nanos";

describe("nanos", () => {
  it("formats nanos strings without Number precision loss", () => {
    expect(nanosToInput("0")).toBe("0");
    expect(nanosToInput("75000000")).toBe("0.075");
    expect(nanosToInput("1000000000")).toBe("1");
    expect(nanosToInput("9223372036854775807")).toBe("9223372036.854775807");
  });
  it("parses input to int64 nanos strings", () => {
    expect(inputToNanos("0")).toBe("0");
    expect(inputToNanos("0.075")).toBe("75000000");
    expect(inputToNanos("1")).toBe("1000000000");
    expect(inputToNanos("0.000000001")).toBe("1");
    expect(inputToNanos("0.0000000001")).toBeNull();
    expect(inputToNanos("-1")).toBeNull();
    expect(inputToNanos("9223372036.854775808")).toBeNull(); // > MaxInt64
  });
  it("returns 0 for malformed nanos strings", () => {
    for (const bad of ["", "   ", "abc", "-1", "-0", "1.5", "1e9"]) {
      expect(nanosToInput(bad)).toBe("0");
    }
  });
  it("rejects malformed and negative input strings", () => {
    for (const bad of ["", "   ", "abc", "-0.075", "1e9", ".5", "1."]) {
      expect(inputToNanos(bad)).toBeNull();
    }
  });
  it("trims surrounding whitespace", () => {
    expect(nanosToInput(" 75000000 ")).toBe("0.075");
    expect(inputToNanos(" 0.075 ")).toBe("75000000");
  });
  it("round-trips MaxInt64", () => {
    const max = "9223372036854775807";
    const text = nanosToInput(max);
    expect(text).toBe("9223372036.854775807");
    expect(inputToNanos(text)).toBe(max);
  });
});
