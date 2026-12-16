import { expect, test } from "@playwright/test";

import { ADMIN_TOKEN, createCredential, login } from "./helpers";

test("manages credentials on the standalone page", async ({ page, request }) => {
  const suffix = Date.now();
  const headers = { Authorization: "Bearer " + ADMIN_TOKEN };
  await login(page);
  await page.getByRole("link", { name: "Credentials" }).click();
  await page.getByRole("button", { name: "New credential" }).click();
  const dialog = page.getByRole("dialog", { name: "New credential" });
  await dialog.getByLabel("Name").fill("page-cred-" + suffix);
  await dialog.getByLabel("API key").fill("sk-page-secret");
  await dialog.getByRole("button", { name: "Create" }).click();

  const row = page.getByTestId("credential-row-page-cred-" + suffix);
  await expect(row).toBeVisible();
  await expect(row).toContainText("sk**********et");

  await row.getByRole("button", { name: "Edit", exact: true }).click();
  const editDialog = page.getByRole("dialog", { name: "Edit credential" });
  await expect(editDialog.getByLabel("API key")).toHaveValue("sk**********et");
  await editDialog.getByLabel("Name").fill("page-cred-renamed-" + suffix);
  await editDialog.getByRole("button", { name: "Save" }).click();
  const renamedRow = page.getByTestId("credential-row-page-cred-renamed-" + suffix);
  await expect(renamedRow).toBeVisible();

  await page.getByPlaceholder("Search credentials").fill("no-such-cred");
  await expect(renamedRow).toHaveCount(0);
  await page.getByPlaceholder("Search credentials").fill("");

  // 修改 API key 后掩码展示跟着变化。
  await renamedRow.getByRole("button", { name: "Edit", exact: true }).click();
  const rotateDialog = page.getByRole("dialog", { name: "Edit credential" });
  await expect(rotateDialog.getByLabel("API key")).toHaveValue("sk**********et");
  const rotatedKey = "sk-rotated-9988";
  const maskedRotated = rotatedKey.slice(0, 2) + "*".repeat(rotatedKey.length - 4) + rotatedKey.slice(-2);
  await rotateDialog.getByLabel("API key").fill(rotatedKey);
  await rotateDialog.getByRole("button", { name: "Save" }).click();
  await expect(rotateDialog).toHaveCount(0);
  await expect(renamedRow).toContainText(maskedRotated);
  await expect(renamedRow).not.toContainText("sk**********et");

  // 未引用的凭据可以成功删除，列表与 API 都不再返回它。
  await renamedRow.getByRole("button", { name: "Delete", exact: true }).click();
  const deleted = page.waitForResponse(
    (res) => res.request().method() === "DELETE" && res.url().includes("/admin/credentials/") && res.ok(),
  );
  await page.getByRole("alertdialog").getByRole("button", { name: "Confirm" }).click();
  await deleted;
  await expect(renamedRow).toHaveCount(0);
  const remaining = await request.get("/admin/credentials", { headers });
  const names = ((await remaining.json()).credentials as Array<{ name: string }>).map((c) => c.name);
  expect(names).not.toContain("page-cred-renamed-" + suffix);

  const credID = await createCredential(request, "page-ref-" + suffix);
  const created = await request.post("/admin/provider-model-groups", {
    headers,
    data: {
      provider: "page-ref-provider", model_id: "page-ref-model-" + suffix, model_name: "Page Ref",
      url: "http://127.0.0.1:19090/v1", model_type: "openai-completions", credential_ids: [credID],
    },
  });
  expect(created.ok()).toBeTruthy();
  await page.reload();
  const refRow = page.getByTestId("credential-row-page-ref-" + suffix);
  await expect(refRow).toContainText("1 model(s)");
  await refRow.getByRole("button", { name: "Delete", exact: true }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Confirm" }).click();
  await expect(page.getByText(/referenced by 1 model/i).first()).toBeVisible();
  await expect(refRow).toBeVisible();
});
