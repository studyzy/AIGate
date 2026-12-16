import { expect, test } from "@playwright/test";

import { createCredential, createCredentialInDialog, login } from "./helpers";

/** createProvider 用 UI 建一家供应商，并手动登记 N 个模型，供编辑用例复用。 */
async function createProvider(
  page: import("@playwright/test").Page,
  provider: string,
  models: Array<{ id: string; context?: string; output?: string; effort?: string }>,
) {
  await page.getByRole("button", { name: "New provider" }).click();
  await page.getByLabel("Provider", { exact: true }).fill(provider);
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await createCredentialInDialog(page, provider + "-cred");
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

  const row = page.getByTestId("provider-row-edit-provider");
  await expect(row).toBeVisible();
  await row.getByText("edit-provider", { exact: true }).click();

  const modelRow = page.getByTestId("model-row-edit-model-a");
  await expect(modelRow).toBeVisible();
  await modelRow.getByRole("button", { name: "Edit", exact: true }).click();
  const drawer = page.getByRole("dialog", { name: "Edit model" });
  await expect(drawer.getByTestId("model-context-window")).toHaveValue("1000000");
  await expect(drawer.getByTestId("model-max-output-tokens")).toHaveValue("8000");
  await expect(drawer.getByRole("checkbox", { name: "high", exact: true })).toBeChecked();

  await drawer.getByLabel("Display name").fill("Edited A");
  await drawer.getByTestId("model-context-window").fill("2M");
  await drawer.getByTestId("model-max-output-tokens").fill("16K");
  await drawer.getByLabel("Daily token quota").fill("500");
  await drawer.getByRole("checkbox", { name: "low", exact: true }).check();
  await drawer.getByRole("button", { name: "Save" }).click();
  await expect(drawer).toHaveCount(0);

  // 落库：表格里名字变了，重新打开模型抽屉回读数字与 effort。
  await expect(modelRow).toContainText("Edited A");
  await modelRow.getByRole("button", { name: "Edit", exact: true }).click();
  const reopened = page.getByRole("dialog", { name: "Edit model" });
  await expect(reopened.getByTestId("model-context-window")).toHaveValue("2000000");
  await expect(reopened.getByTestId("model-max-output-tokens")).toHaveValue("16000");
  await expect(reopened.getByLabel("Daily token quota")).toHaveValue("500");
  await expect(reopened.getByRole("checkbox", { name: "low", exact: true })).toBeChecked();
  await expect(reopened.getByRole("checkbox", { name: "high", exact: true })).toBeChecked();

  // 改了不保存：取消后草稿丢弃，重开仍是已保存的 2000000。
  await reopened.getByTestId("model-context-window").fill("4M");
  await reopened.getByRole("button", { name: "Cancel" }).click();
  await expect(reopened).toHaveCount(0);
  await modelRow.getByRole("button", { name: "Edit", exact: true }).click();
  const again = page.getByRole("dialog", { name: "Edit model" });
  await expect(again.getByTestId("model-context-window")).toHaveValue("2000000");
  await again.getByRole("button", { name: "Cancel" }).click();
});

test("blocks saving when an existing model's token value is invalid", async ({ page }) => {
  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await createProvider(page, "edit-invalid", [{ id: "invalid-model" }]);

  const row = page.getByTestId("provider-row-edit-invalid");
  await expect(row).toBeVisible();
  await row.getByText("edit-invalid", { exact: true }).click();
  const modelRow = page.getByTestId("model-row-invalid-model");
  await expect(modelRow).toBeVisible();
  await modelRow.getByRole("button", { name: "Edit", exact: true }).click();
  const drawer = page.getByRole("dialog", { name: "Edit model" });
  await drawer.getByTestId("model-context-window").fill("abc");
  await drawer.getByRole("button", { name: "Save" }).click();

  await expect(page.getByText("Enter a non-negative integer — 128K / 1M shorthand is accepted")).toBeVisible();
  // 抽屉没关：请求没有发出去。
  await expect(drawer).toBeVisible();
  await drawer.getByRole("button", { name: "Cancel" }).click();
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

  await row.getByText("edit-multi", { exact: true }).click();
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
