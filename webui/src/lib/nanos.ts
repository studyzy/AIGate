// 纳元金额跨 API 一律使用十进制字符串，禁止用 Number 承载（避免 >2^53 精度丢失）。
export const NANOS_PER_UNIT = 1_000_000_000n;
const DIGITS_PATTERN = /^\d+$/;
const NANOS_PATTERN = /^\d+(?:\.\d{1,9})?$/;
const MAX_INT64 = 9_223_372_036_854_775_807n;

/** nanosToInput 把十进制纳元串转成可编辑的币种单位文本（去掉尾零，最多 9 位小数）。 */
export function nanosToInput(nanos: string): string {
  const text = nanos.trim();
  if (!DIGITS_PATTERN.test(text)) return "0";
  const value = BigInt(text);
  const whole = value / NANOS_PER_UNIT;
  const frac = (value % NANOS_PER_UNIT).toString().padStart(9, "0").replace(/0+$/, "");
  return whole.toString() + (frac ? "." + frac : "");
}

/** inputToNanos 把币种单位文本转成十进制纳元串；非法/负值/超 int64/超过 9 位小数返回 null。 */
export function inputToNanos(raw: string): string | null {
  const text = raw.trim();
  if (text === "" || !NANOS_PATTERN.test(text)) return null;
  const [whole, fraction = ""] = text.split(".");
  const value = BigInt(whole) * NANOS_PER_UNIT + BigInt(fraction.padEnd(9, "0"));
  if (value > MAX_INT64) return null;
  return value.toString();
}
