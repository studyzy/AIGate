import { expect, test } from "@playwright/test";

import { createCredential, login } from "./helpers";

/** createProvider 用 UI 建一家供应商，并手动登记 N 个模型，供编辑用例复用。 */
async function createProvider(
  page: import("@playwright/test").Page,
  provider: string,
  models: Array<{ id: string; context?: string; output?: string; effort?: string }>,
) {
  await page.getByRole("button", { name: "New provider" }).click();
  await page.getByLabel("Provider", { exact: true }).fill(provider);
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await page.getByLabel("Credential name").fill(provider + "-cred");
  await page.getByPlaceholder("sk-...").fill("sk-mock");
  await page.getByRole("button", { name: "Add model" }).click();
  for (const model of models) {
    await page.getByTestId("manual-model-id").fill(model.id);
    if (model.context) await page.getByTestId("model-context-window").fill(model.context);
    if (model.output) await page.getByTestId("model-max-output-tokens").fill(model.output);
    if (model.effort) await page.getByRole("checkbox", { name: model.effort, exact: true }).check();
    await page.getByRole("button", { name: "Add", exact: true }).click();
    await page.getByTestId("manual-model-id").fill("");
  }
  await page.getByRole("button", { name: "Save" }).click();
}

test("lists the provider's existing models and edits them in place", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await createProvider(page, "edit-provider", [
    { id: "edit-model-a", context: "1M", output: "8K", effort: "high" },
    { id: "edit-model-b" },
  ]);

  // 点「编辑」：现有模型必须直接带出来，而不是只有空表单。
  const row = page.getByTestId("provider-row-edit-provider");
  await expect(row).toBeVisible();
  await row.getByRole("button", { name: "Edit", exact: true }).click();
  await expect(page.getByText("Existing models (2)")).toBeVisible();
  const rowA = page.getByTestId("existing-model-edit-model-a");
  await expect(rowA).toContainText("Window 1000000 · Output 8000 · Effort high");
  await expect(page.getByTestId("existing-model-edit-model-b")).toContainText("Window — · Output — · Effort —");
  // 只填 id 的模型：展开后两个上限是空输入，而不是 0。
  await page.getByTestId("existing-model-edit-model-b").getByRole("button", { name: "Expand" }).click();
  await expect(page.getByTestId("existing-edit-model-b-context-window")).toHaveValue("");
  await expect(page.getByTestId("existing-edit-model-b-max-output-tokens")).toHaveValue("");

  // 就地改：显示名 + 简写窗口/输出 + effort，摘要实时跟着变。
  await rowA.getByRole("button", { name: "Expand" }).click();
  await page.getByTestId("existing-name-edit-model-a").fill("Edited A");
  await page.getByTestId("existing-edit-model-a-context-window").fill("2M");
  await page.getByTestId("existing-edit-model-a-max-output-tokens").fill("16K");
  await rowA.getByRole("checkbox", { name: "low", exact: true }).check();
  await page.getByTestId("existing-quota-edit-model-a").fill("500");
  await page.getByTestId("existing-enabled-edit-model-a").uncheck();
  await expect(rowA).toContainText("Edited A · Window 2000000 · Output 16000 · Effort high,low");
  await page.getByRole("button", { name: "Save" }).click();

  // 落库：表格里名字变了，模型抽屉回读数字、id 未变。
  await page.getByText("edit-provider", { exact: true }).first().click();
  await expect(page.getByTestId("model-row-edit-model-a")).toContainText("Edited A");
  await expect(page.getByTestId("model-row-edit-model-a")).toContainText("Disabled");
  await page.getByTestId("model-row-edit-model-a").getByRole("button", { name: "Edit", exact: true }).click();
  await expect(page.getByTestId("model-context-window")).toHaveValue("2000000");
  await expect(page.getByTestId("model-max-output-tokens")).toHaveValue("16000");
  await page.getByRole("button", { name: "Cancel" }).click();

  // 改了不保存：取消后草稿丢弃。
  await row.getByRole("button", { name: "Edit", exact: true }).click();
  await page.getByTestId("existing-model-edit-model-a").getByRole("button", { name: "Expand" }).click();
  await page.getByTestId("existing-edit-model-a-context-window").fill("4M");
  await page.getByRole("button", { name: "Cancel" }).click();
  await row.getByRole("button", { name: "Edit", exact: true }).click();
  await expect(page.getByTestId("existing-model-edit-model-a")).toContainText("Window 2000000");
  await page.getByTestId("existing-model-edit-model-a").getByRole("button", { name: "Expand" }).click();
  await expect(page.getByTestId("existing-quota-edit-model-a")).toHaveValue("500");
  await expect(page.getByTestId("existing-enabled-edit-model-a")).not.toBeChecked();
  await page.getByRole("button", { name: "Cancel" }).click();
});

test("blocks saving when an existing model's token value is invalid", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await createProvider(page, "edit-invalid", [{ id: "invalid-model" }]);

  await page.getByTestId("provider-row-edit-invalid").getByRole("button", { name: "Edit", exact: true }).click();
  await page.getByTestId("existing-model-invalid-model").getByRole("button", { name: "Expand" }).click();
  await page.getByTestId("existing-invalid-model-context-window").fill("abc");
  await page.getByRole("button", { name: "Save" }).click();

  await expect(page.getByText("Enter a non-negative integer — 128K / 1M shorthand is accepted")).toBeVisible();
  // 抽屉没关：请求没有发出去。
  await expect(page.getByRole("button", { name: "Save" })).toBeVisible();
  await page.getByRole("button", { name: "Cancel" }).click();
});

test("keeps each existing model's own endpoint when saving", async ({ page, request }) => {
  const headers = { Authorization: "Bearer e2e-admin" };
  const credentialID = await createCredential(request, "edit-multi-cred");
  for (const [id, url] of [
    ["multi-a", "http://127.0.0.1:19090/v1"],
    ["multi-b", "http://127.0.0.1:19090/v1beta"],
  ] as const) {
    const res = await request.post("/admin/provider-models", {
      headers,
      data: {
        provider: "edit-multi",
        model_id: id,
        model_name: "Multi " + id,
        url,
        model_type: "openai-completions",
        credential_id: credentialID,
      },
    });
    expect(res.ok()).toBeTruthy();
  }

  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  const row = page.getByTestId("provider-row-edit-multi");
  await expect(row).toBeVisible();
  // 什么都不改直接保存：统一 patch 不能把各模型的端点压平。
  await row.getByRole("button", { name: "Edit", exact: true }).click();
  await page.getByRole("button", { name: "Save" }).click();

  await page.getByText("edit-multi", { exact: true }).first().click();
  await expect(page.getByTestId("model-row-multi-a")).toContainText("http://127.0.0.1:19090/v1");
  await expect(page.getByTestId("model-row-multi-b")).toContainText("http://127.0.0.1:19090/v1beta");
});
test("does not roll back fields the user never touched", async ({ page, request }) => {
  const headers = { Authorization: "Bearer e2e-admin" };
  const credentialID = await createCredential(request, "edit-untouched-cred");
  const created = await request.post("/admin/provider-models", {
    headers,
    data: {
      provider: "edit-untouched",
      model_id: "untouched-model",
      model_name: "Untouched",
      url: "http://127.0.0.1:19090/v1",
      model_type: "openai-completions",
      credential_id: credentialID,
    },
  });
  expect(created.ok()).toBeTruthy();
  const modelId = (await created.json()).id as number;

  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  const row = page.getByTestId("provider-row-edit-untouched");
  await expect(row).toBeVisible();

  // 先打开抽屉（快照停在加载时的值），再模拟另一个管理端改配额。
  await row.getByRole("button", { name: "Edit", exact: true }).click();
  const patched = await request.put("/admin/provider-models/" + modelId, { headers, data: { quota_day: 1234 } });
  expect(patched.ok()).toBeTruthy();

  // 只改供应商名并保存：没碰过的行字段不能被旧快照写回去。
  await page.getByLabel("Provider", { exact: true }).fill("edit-untouched-renamed");
  await page.getByRole("button", { name: "Save" }).click();

  const after = await request.get("/admin/provider-models/" + modelId, { headers });
  expect((await after.json()).quota_day).toBe(1234);
});
