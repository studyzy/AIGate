import { expect, test } from "@playwright/test";

import { createCredentialInDialog, login } from "./helpers";

test("creates a provider and its models without the upstream model list", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await page.getByRole("button", { name: "New provider" }).click();
  await page.getByLabel("Provider", { exact: true }).fill("manual-provider");
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await createCredentialInDialog(page, "manual-cred");

  // 全程不点「Fetch models」：手动路径必须独立可用。
  await page.getByRole("button", { name: "Add model" }).click();
  await page.getByTestId("manual-model-id").fill("manual-model-a");
  await page.getByTestId("manual-model-name").fill("Manual A");
  await page.getByTestId("model-context-window").fill("1M");
  await page.getByTestId("model-max-output-tokens").fill("128K");
  await page.getByLabel("Accepts image input").check();
  await page.getByRole("checkbox", { name: "low", exact: true }).check();
  await page.getByRole("checkbox", { name: "high", exact: true }).check();
  await page.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.getByText("Window 1000000 · Output 128000 · Effort low,high")).toBeVisible();

  // 只填 id 的模型：两个上限留空 = 未配置。
  await page.getByTestId("manual-model-id").fill("manual-model-b");
  await page.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.getByTestId("pending-manual-model-b")).toBeVisible();

  // 重复添加要被挡住，列表不增加。
  await page.getByTestId("manual-model-id").fill("manual-model-b");
  await page.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.getByText("This model already exists under this provider")).toBeVisible();
  await expect(page.getByTestId("pending-manual-model-b")).toHaveCount(1);

  // 加错了能删掉，且不会被创建。
  await page.getByTestId("manual-model-id").fill("manual-model-drop");
  await page.getByRole("button", { name: "Add", exact: true }).click();
  await page.getByTestId("pending-manual-model-drop").getByRole("button", { name: "Delete" }).click();
  await expect(page.getByTestId("pending-manual-model-drop")).toHaveCount(0);

  await page.getByRole("button", { name: "Save" }).click();

  const providerRow = page.getByText("manual-provider", { exact: true }).first();
  await expect(providerRow).toBeVisible();
  await providerRow.click();
  await expect(page.getByTestId("model-row-manual-model-a")).toBeVisible();
  await expect(page.getByTestId("model-row-manual-model-b")).toBeVisible();
  await expect(page.getByTestId("model-row-manual-model-drop")).toHaveCount(0);

  // 能力参数确实落库，并且回显数字。
  await page.getByTestId("model-row-manual-model-a").getByRole("button", { name: "Edit" }).click();
  await expect(page.getByTestId("model-context-window")).toHaveValue("1000000");
  await expect(page.getByTestId("model-max-output-tokens")).toHaveValue("128000");
  await expect(page.getByRole("checkbox", { name: "low", exact: true })).toBeChecked();
  await expect(page.getByRole("checkbox", { name: "high", exact: true })).toBeChecked();

  // 编辑抽屉里同样吃简写：1000000 → 2M → 2000000。
  await page.getByTestId("model-context-window").fill("2M");
  await page.getByRole("button", { name: "Save" }).click();
  await page.getByTestId("model-row-manual-model-a").getByRole("button", { name: "Edit" }).click();
  await expect(page.getByTestId("model-context-window")).toHaveValue("2000000");
  await page.getByRole("button", { name: "Cancel" }).click();

  // 只填 id 的模型回显空串，而不是 0。
  await page.getByTestId("model-row-manual-model-b").getByRole("button", { name: "Edit" }).click();
  await expect(page.getByTestId("model-context-window")).toHaveValue("");
  await expect(page.getByTestId("model-max-output-tokens")).toHaveValue("");
});

test("manual entry wins over a fetched duplicate", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await page.getByRole("button", { name: "New provider" }).click();
  await page.getByLabel("Provider", { exact: true }).fill("manual-provider-dup");
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await createCredentialInDialog(page, "manual-cred-dup");

  // 上游返回 mock-model-e2e 与 mock-model-fallback，两个都默认勾上。
  await page.getByRole("button", { name: "Fetch models" }).click();
  await expect(page.getByRole("checkbox", { name: "mock-model-e2e" })).toBeChecked();
  // 上游返回的另一个模型取消勾选：本用例只验证「手动优先」，不该把无关模型写进共享库。
  await page.getByRole("checkbox", { name: "mock-model-fallback" }).uncheck();
  await page.getByRole("checkbox", { name: "mock-model-rich" }).uncheck();

  // 手动再登记同名模型：拉取那一行变成不可选，最终只建一条且带手动填的窗口。
  // 显示名取唯一值，避免与其他 spec 的上游展示名撞车。
  await page.getByRole("button", { name: "Add model" }).click();
  await page.getByTestId("manual-model-id").fill("mock-model-e2e");
  await page.getByTestId("manual-model-name").fill("Dup E2E");
  await page.getByTestId("model-context-window").fill("2M");
  await page.getByRole("button", { name: "Add", exact: true }).click();
  await expect(page.getByRole("checkbox", { name: "mock-model-e2e" })).toBeDisabled();

  await page.getByRole("button", { name: "Save" }).click();
  const providerRow = page.getByText("manual-provider-dup", { exact: true }).first();
  await expect(providerRow).toBeVisible();
  await providerRow.click();
  // 本用例只该建出这一条：不顺带把无关模型写进共享库，免得污染其他 spec 的上游清单。
  await expect(page.getByTestId(/^model-row-/)).toHaveCount(1);
  await expect(page.getByTestId("model-row-mock-model-e2e")).toHaveCount(1);
  await page.getByTestId("model-row-mock-model-e2e").getByRole("button", { name: "Edit" }).click();
  await expect(page.getByTestId("model-context-window")).toHaveValue("2000000");
});

test("requires a credential before saving", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await page.getByRole("button", { name: "New provider" }).click();
  await page.getByLabel("Provider", { exact: true }).fill("no-cred-provider");
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await page.getByRole("button", { name: "Add model" }).click();
  await page.getByTestId("manual-model-id").fill("no-cred-model");
  await page.getByRole("button", { name: "Add", exact: true }).click();
  // 凭据区本身就有同样的琥珀色提示，提交后底部还会出现红色错误文案；必须两条同时存在才算拦截生效。
  const credRequired = "Select at least one credential (or No credential)";
  const posts: string[] = [];
  page.on("request", (req) => {
    if (req.method() === "POST" && req.url().includes("/admin/provider-model-groups")) posts.push(req.url());
  });
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByText(credRequired, { exact: true })).toHaveCount(2);
  await expect(page.locator("p.text-amber-600", { hasText: credRequired })).toHaveCount(1);
  await expect(page.locator("p.text-red-600", { hasText: credRequired })).toHaveCount(1);
  await expect(page.getByRole("dialog")).toBeVisible();
  expect(posts).toHaveLength(0);
  await page.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByText("no-cred-provider", { exact: true })).toHaveCount(0);
});
