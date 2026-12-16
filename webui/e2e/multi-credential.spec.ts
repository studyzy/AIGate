import { expect, test } from "@playwright/test";

import { ADMIN_TOKEN, createCredential, login } from "./helpers";

test("aggregates 2 credentials × 2 models as 2 model rows and syncs one price", async ({ page, request }) => {
  const headers = { Authorization: "Bearer " + ADMIN_TOKEN };
  const suffix = Date.now();
  const credA = "mc-a-" + suffix;
  const credB = "mc-b-" + suffix;
  const credAId = await createCredential(request, credA);
  const credBId = await createCredential(request, credB);

  await login(page);
  await page.getByRole("link", { name: "Providers" }).click();
  await page.getByRole("button", { name: "New provider" }).click();
  const provider = "multi-cred-" + suffix;
  await page.getByLabel("Provider", { exact: true }).fill(provider);
  await page.getByLabel("Endpoint").fill("http://127.0.0.1:19090/v1");
  await page.getByRole("checkbox", { name: credA }).check();
  await page.getByRole("checkbox", { name: credB }).check();

  await page.getByRole("button", { name: "Add model" }).click();
  for (const id of ["mc-model-a", "mc-model-b"]) {
    await page.getByTestId("manual-model-id").fill(id);
    await page.getByRole("button", { name: "Add", exact: true }).click();
  }
  await page.getByRole("button", { name: "Save" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);

  const listRes = await request.get("/admin/provider-models", { headers });
  const rows = ((await listRes.json()).models as { id: number; provider: string; model_id: string; credential_id: number }[])
    .filter((m) => m.provider === provider);
  expect(rows).toHaveLength(4);
  expect(new Set(rows.map((r) => r.model_id))).toEqual(new Set(["mc-model-a", "mc-model-b"]));
  expect(new Set(rows.map((r) => r.credential_id))).toEqual(new Set([credAId, credBId]));

  const providerRow = page.getByTestId("provider-row-" + provider);
  await expect(providerRow).toBeVisible();
  await expect(providerRow).toContainText(credA);
  await expect(providerRow).toContainText(credB);
  await providerRow.getByText(provider, { exact: true }).click();
  await expect(page.getByTestId("model-row-mc-model-a")).toBeVisible();
  await expect(page.getByTestId("model-row-mc-model-b")).toBeVisible();
  await expect(page.getByTestId("model-row-mc-model-a")).toContainText("2 variant");

  await page.getByTestId("model-row-mc-model-a").getByRole("button", { name: "Expand" }).click();
  const variantRows = page.getByTestId(/^variant-row-/);
  await expect(variantRows).toHaveCount(2);
  await expect(variantRows.filter({ hasText: credA })).toHaveCount(1);
  await expect(variantRows.filter({ hasText: credB })).toHaveCount(1);

  await page.getByTestId("model-row-mc-model-a").getByRole("button", { name: "Prices" }).click();
  const priceDrawer = page.getByRole("dialog", { name: "Prices" });
  await priceDrawer.getByTestId("price-currency-select").selectOption("USD");
  const saved = page.waitForResponse(
    (res) =>
      res.request().method() === "PUT" &&
      res.url().includes("/admin/provider-model-groups/") &&
      res.ok(),
  );
  await priceDrawer.getByRole("button", { name: "Save settings" }).click();
  await saved;

  // 真正追加一份价目快照：组内两个凭据变体必须共享同一份当前价目。
  await priceDrawer.getByTestId("price-offpeak_output_micros").fill("8");
  const priceAdded = page.waitForResponse(
    (res) =>
      res.request().method() === "POST" &&
      res.url().includes("/admin/provider-model-groups/") &&
      res.url().endsWith("/prices") &&
      res.status() === 201,
  );
  await priceDrawer.getByRole("button", { name: "Add price" }).click();
  await priceAdded;
  await page.keyboard.press("Escape");
  await expect(priceDrawer).toHaveCount(0);

  const after = await request.get("/admin/provider-models", { headers });
  const modelARows = ((await after.json()).models as Array<{
    model_id: string;
    provider: string;
    currency: string;
    current_price: {
      currency: string;
      peak_output_micros: number;
      offpeak_output_micros: number;
    } | null;
  }>).filter((m) => m.provider === provider && m.model_id === "mc-model-a");
  expect(modelARows).toHaveLength(2);
  for (const row of modelARows) expect(row.currency).toBe("USD");
  expect(modelARows.every((row) => row.current_price !== null)).toBe(true);
  const snapshots = modelARows.map((row) => ({
    currency: row.current_price?.currency,
    peakOutput: row.current_price?.peak_output_micros,
    offpeakOutput: row.current_price?.offpeak_output_micros,
  }));
  expect(snapshots[0]).toEqual({ currency: "USD", peakOutput: 0, offpeakOutput: 8_000_000 });
  expect(snapshots[1]).toEqual(snapshots[0]);

  await page.getByTestId("model-row-mc-model-a").getByRole("button", { name: "Delete", exact: true }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Confirm" }).click();
  await expect(page.getByTestId("model-row-mc-model-a")).toHaveCount(0);
  const finalRes = await request.get("/admin/provider-models", { headers });
  const finalRows = ((await finalRes.json()).models as { provider: string; model_id: string }[])
    .filter((m) => m.provider === provider);
  expect(finalRows.filter((r) => r.model_id === "mc-model-a")).toHaveLength(0);
  expect(finalRows.filter((r) => r.model_id === "mc-model-b")).toHaveLength(2);
});
