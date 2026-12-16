import { expect, test } from "@playwright/test";

import { login } from "./helpers";

test("fetched model capabilities are shown and saved", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await page.getByRole("button", { name: "New provider" }).click();
  await page.getByLabel("Provider", { exact: true }).fill("metadata-provider");
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await page.getByLabel("Credential name").fill("metadata-cred");
  await page.getByPlaceholder("sk-...").fill("sk-mock");

  await page.getByRole("button", { name: "Fetch models" }).click();
  const summary = page.getByTestId("fetch-meta-mock-model-rich");
  await expect(summary).toBeVisible();
  await expect(summary).toContainText("Rich Mock");
  await expect(summary).toContainText("200000");
  await expect(summary).toContainText("64000");
  await expect(summary).toContainText("Image");
  await expect(summary).toContainText("low,high");

  // 只声明了 id 的模型不渲染占位摘要（否则每行都是「— · — · —」）。
  await expect(page.getByTestId("fetch-meta-mock-model-e2e")).toHaveCount(0);

  // 只保存富能力模型，避免把无关模型写进共享库。
  await page.getByRole("checkbox", { name: "mock-model-e2e" }).uncheck();
  await page.getByRole("checkbox", { name: "mock-model-fallback" }).uncheck();
  await page.getByRole("button", { name: "Save" }).click();

  const providerRow = page.getByText("metadata-provider", { exact: true }).first();
  await expect(providerRow).toBeVisible();
  await providerRow.click();
  await page.getByTestId("model-row-mock-model-rich").getByRole("button", { name: "Edit" }).click();
  await expect(page.getByTestId("model-context-window")).toHaveValue("200000");
  await expect(page.getByTestId("model-max-output-tokens")).toHaveValue("64000");
  await expect(page.getByLabel("Accepts image input")).toBeChecked();
  await expect(page.getByRole("checkbox", { name: "low", exact: true })).toBeChecked();
  await expect(page.getByRole("checkbox", { name: "high", exact: true })).toBeChecked();
  await expect(page.getByRole("checkbox", { name: "none", exact: true })).not.toBeChecked();
});
