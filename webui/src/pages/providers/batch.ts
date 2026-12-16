/** runBatch 串行执行并收集失败数与首个错误信息：批量操作要能告诉调用方「几项没成功、原因是什么」。 */
export type BatchResult = { failed: number; firstError: string | null };

export async function runBatch<T>(items: T[], fn: (item: T) => Promise<unknown>): Promise<BatchResult> {
  let failed = 0;
  let firstError: string | null = null;
  for (const item of items) {
    try {
      await fn(item);
    } catch (err) {
      failed += 1;
      if (firstError === null) firstError = err instanceof Error ? err.message : String(err);
    }
  }
  return { failed, firstError };
}
