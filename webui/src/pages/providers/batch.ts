/** runBatch 串行执行并收集失败数：批量操作要能告诉调用方「几项没成功」，而不是静默半途而废。 */
export async function runBatch<T>(items: T[], fn: (item: T) => Promise<unknown>): Promise<number> {
  let failed = 0;
  for (const item of items) {
    try {
      await fn(item);
    } catch {
      failed += 1;
    }
  }
  return failed;
}
