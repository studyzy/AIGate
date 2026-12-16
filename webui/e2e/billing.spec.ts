import { expect, test } from "@playwright/test";

import { ADMIN_TOKEN, login, seed } from "./helpers";

// 计费配置的用户路径：模型币种/峰谷开关 → 价目抽屉（基础 4 价 + 扩展费率 + 峰谷时段）→
// 调价（追加快照不回溯）→ 纠错（修正并重算历史）→ 被引用快照禁用删除 → 日历 → 汇率。

test("configures model currency, peak pricing, prices, adjustments and corrections", async ({ page, request }) => {
  const headers = { Authorization: "Bearer " + ADMIN_TOKEN };
  const suffix = String(Date.now());
  const { modelName, modelID, modelKey, token } = await seed(request, suffix);
  await login(page);

  await page.goto("/ui/providers");
  // 模型行在供应商分组里，分组默认折叠，先展开。
  const group = page.getByRole("button", { name: /^OA openai/ });
  await expect(group).toBeVisible();
  if ((await group.getAttribute("aria-expanded")) === "false") await group.click();

  // modelRow 定位到本用例创建的那一行（其他用例的模型可能也在同一分组里）。
  const modelRow = page
    .locator("div.rounded-lg", { has: page.getByText(modelName, { exact: true }) })
    .last();
  await expect(modelRow).toBeVisible();
  await modelRow.getByRole("button", { name: "Edit" }).click();

  // 布局回归：grid 的列轨道数必须等于子元素数，且相邻单元格不重叠。
  // 上一版声明了 7 个轨道却只填 6 个单元格，按钮被挤到价格列、文字互相压盖。
  const layout = await modelRow.evaluate((row) => {
    const cells = [...row.children] as HTMLElement[];
    const tracks = getComputedStyle(row).gridTemplateColumns.split(" ").filter(Boolean).length;
    // 检测可见重叠：任一单元格的左边不得越过前一单元格内容的右边界。
    let overlap = false;
    for (let i = 1; i < cells.length; i += 1) {
      const prev = cells[i - 1].getBoundingClientRect();
      const cur = cells[i].getBoundingClientRect();
      if (cur.left < prev.left) overlap = true;
      if (i <= 4 && cur.left < cells[i - 1].getBoundingClientRect().right - 1) overlap = true;
    }
    const actions = cells[cells.length - 1].getBoundingClientRect();
    const rowBox = row.getBoundingClientRect();
    return {
      tracks,
      cells: cells.length,
      overlap,
      actionsRightGap: rowBox.right - actions.right,
    };
  });
  expect(layout.tracks).toBe(layout.cells);
  expect(layout.overlap).toBe(false);
  // 按钮组贴住行的右边缘（允许 padding 余量）。
  expect(layout.actionsRightGap).toBeLessThan(40);

  // 模型编辑抽屉只编辑模型能力：上下文窗口、输出上限、图片、effort 等级。
  const drawer = page.getByRole("dialog", { name: "Edit model" });
  await expect(drawer).toBeVisible();
  // 计价状态只在列表里露出，模型抽屉里不再重复（避免同一信息出现在两处）。
  await expect(drawer.getByTestId("model-current-price")).toHaveCount(0);
  // 币种以价目快照为准，模型币种为空时列表只提示「缺价目」。
  await expect(modelRow.getByTestId("model-price-status")).toContainText("No price");
  await drawer.getByTestId("model-context-window").fill("128000");
  await drawer.getByTestId("model-max-output-tokens").fill("8192");
  await drawer.getByTestId("model-supports-image").check();
  await drawer.getByTestId("model-effort-levels").getByRole("checkbox", { name: "high", exact: true }).check();
  await drawer.getByTestId("model-effort-levels").getByRole("checkbox", { name: "low", exact: true }).check();
  await drawer.getByRole("button", { name: "Save" }).click();
  await expect(drawer).toHaveCount(0);

  // 保存后回显：能力字段持久化，且 effort 由服务端按阶梯升序归一化。
  await modelRow.getByRole("button", { name: "Edit" }).click();
  await expect(drawer.getByTestId("model-context-window")).toHaveValue("128000");
  await expect(drawer.getByTestId("model-max-output-tokens")).toHaveValue("8192");
  await expect(drawer.getByTestId("model-supports-image")).toBeChecked();
  await expect(drawer.getByTestId("model-effort-levels").getByRole("checkbox", { name: "high", exact: true })).toBeChecked();
  await expect(drawer.getByTestId("model-effort-levels").getByRole("checkbox", { name: "low", exact: true })).toBeChecked();
  await expect(drawer.getByTestId("model-effort-levels").getByRole("checkbox", { name: "medium", exact: true })).not.toBeChecked();
  await page.keyboard.press("Escape");
  await expect(drawer).toHaveCount(0);

  // 价目抽屉承担计价配置：币种 + 两个开关在这里落地，再追加价目。
  await modelRow.getByRole("button", { name: "Prices" }).click();
  const priceDrawer = page.getByRole("dialog", { name: "Prices" });
  await expect(priceDrawer).toBeVisible();
  await expect(priceDrawer.getByText("No prices yet")).toBeVisible();

  await priceDrawer.getByTestId("price-currency-select").selectOption("CNY");
  await priceDrawer.getByTestId("price-peak-pricing").check();
  await priceDrawer.getByTestId("price-upstream-cost").uncheck();
  const [settingsResp] = await Promise.all([
    page.waitForResponse(
      (res) => res.url().endsWith("/admin/provider-model-groups/" + modelID) && res.request().method() === "PUT",
    ),
    priceDrawer.getByRole("button", { name: "Save settings" }).click(),
  ]);
  expect(settingsResp.ok()).toBeTruthy();

  // 开关是模型级配置，重开抽屉后必须保持。
  await page.keyboard.press("Escape");
  await expect(priceDrawer).toHaveCount(0);
  await modelRow.getByRole("button", { name: "Prices" }).click();
  await expect(priceDrawer.getByTestId("price-currency-select")).toHaveValue("CNY");
  await expect(priceDrawer.getByTestId("price-peak-pricing")).toBeChecked();
  await expect(priceDrawer.getByTestId("price-upstream-cost")).not.toBeChecked();

  // 基础 4 价按币种单位录入，提交时换算成纳元十进制字符串。
  await expect(priceDrawer.getByTestId("price-base-input_nanos")).toBeVisible();
  await priceDrawer.getByTestId("price-base-input_nanos").fill("0.075");
  await priceDrawer.getByTestId("price-base-output_nanos").fill("4");
  await priceDrawer.getByTestId("price-base-cache_read_nanos").fill("0.015");
  await priceDrawer.getByTestId("price-base-cache_write_nanos").fill("0.05");

  // 峰谷时段：时区 + 一个工作日窗口。
  await priceDrawer.getByTestId("peak-timezone").selectOption("Asia/Shanghai");
  await priceDrawer.getByRole("button", { name: "Add window" }).click();
  const peakWindow = priceDrawer.getByTestId("peak-window-0");
  await peakWindow.getByRole("checkbox", { name: "Mon" }).check();
  await peakWindow.getByRole("checkbox", { name: "Fri" }).check();
  await peakWindow.getByLabel("Start").fill("09:00");
  await peakWindow.getByLabel("End").fill("12:00");

  // 扩展费率：output / peak / 上下文下限 0 / 金额 8。
  await priceDrawer.getByTestId("price-rate-add").click();
  await priceDrawer.getByTestId("price-rate-0-component").selectOption("output");
  await priceDrawer.getByTestId("price-rate-0-period").selectOption("peak");
  await priceDrawer.getByTestId("price-rate-0-context").fill("0");
  await priceDrawer.getByTestId("price-rate-0-amount").fill("8");

  const [appendReq] = await Promise.all([
    page.waitForRequest(
      (req) => req.url().endsWith("/admin/provider-model-groups/" + modelID + "/prices") && req.method() === "POST",
    ),
    priceDrawer.getByTestId("price-submit-append").click(),
  ]);
  const appendBody = appendReq.postDataJSON() as {
    currency: string;
    effective_at: string;
    peak_hours: string;
    base: Record<string, string>;
    rates: { component: string; period: string; context_min_tokens: number; amount_nanos: string }[];
  };
  expect(appendBody.currency).toBe("CNY");
  expect(appendBody.base).toEqual({
    input_nanos: "75000000",
    output_nanos: "4000000000",
    cache_read_nanos: "15000000",
    cache_write_nanos: "50000000",
  });
  expect(appendBody.rates).toEqual([
    { component: "output", period: "peak", context_min_tokens: 0, amount_nanos: "8000000000" },
  ]);
  expect(typeof appendBody.base.input_nanos).toBe("string");
  expect(typeof appendBody.rates[0].amount_nanos).toBe("string");
  const schedule = JSON.parse(appendBody.peak_hours);
  expect(schedule.timezone).toBe("Asia/Shanghai");
  expect(schedule.windows).toHaveLength(1);

  await expect(priceDrawer.getByTestId("price-version")).toHaveCount(1);
  const firstVersion = priceDrawer.getByTestId("price-version").first();
  await expect(firstVersion.getByTestId("price-row-base")).toContainText("Input 0.075");
  await expect(firstVersion.getByTestId("price-row-base")).toContainText("Output 4");
  await expect(firstVersion.getByTestId("price-row-rates")).toContainText("Output");
  await expect(firstVersion.getByTestId("price-row-rates")).toContainText("Peak");
  await expect(firstVersion.getByTestId("price-row-rates")).toContainText("8");

  // 服务端落库的形状：base/rates 的金额都是纳元字符串。
  const pricesResp = await request.get("/admin/provider-models/" + modelID + "/prices", { headers });
  expect(pricesResp.ok()).toBeTruthy();
  const firstPriceBody = await pricesResp.json();
  expect(firstPriceBody.prices).toHaveLength(1);
  const firstPrice = firstPriceBody.prices[0] as {
    id: number;
    currency: string;
    base: Record<string, string>;
    rates: { component: string; period: string; context_min_tokens: number; amount_nanos: string }[];
    peak_hours: string;
  };
  expect(firstPrice.currency).toBe("CNY");
  expect(firstPrice.base).toEqual({
    input_nanos: "75000000",
    output_nanos: "4000000000",
    cache_read_nanos: "15000000",
    cache_write_nanos: "50000000",
  });
  expect(firstPrice.rates).toHaveLength(1);
  expect(firstPrice.rates[0]).toMatchObject({
    component: "output",
    period: "peak",
    context_min_tokens: 0,
    amount_nanos: "8000000000",
  });
  expect(JSON.parse(firstPrice.peak_hours).timezone).toBe("Asia/Shanghai");
  const firstPriceID = firstPrice.id;

  // 模型级能力字段与开关走 /admin/provider-models，不从价目行读。
  const modelResp = await request.get("/admin/provider-models/" + modelID, { headers });
  expect(modelResp.ok()).toBeTruthy();
  const model = await modelResp.json();
  expect(model.context_window).toBe(128000);
  expect(model.max_output_tokens).toBe(8192);
  expect(model.supports_image).toBe(true);
  expect(model.effort_levels).toEqual(["low", "high"]);
  expect(model.currency).toBe("CNY");
  expect(model.enable_peak_pricing).toBe(true);
  expect(model.use_upstream_cost).toBe(false);

  // 产生一条引用第一份快照的用量，供后续纠错重算与被引用删除校验。
  const chat = await request.post("/v1/chat/completions", {
    headers: { Authorization: "Bearer " + token },
    data: { model: modelKey, messages: [{ role: "user", content: "ping" }] },
  });
  expect(chat.ok()).toBeTruthy();
  await expect
    .poll(async () => {
      const res = await request.get("/admin/provider-models/" + modelID + "/prices", { headers });
      if (!res.ok()) return 0;
      const body = await res.json();
      const row = (body.prices as { id: number; usage_count: number }[]).find((p) => p.id === firstPriceID);
      return row?.usage_count ?? 0;
    })
    .toBeGreaterThan(0);

  // 调价：追加一条未来生效的新快照（输出 4 → 5），旧快照不受影响。
  await priceDrawer.getByTestId("price-base-output_nanos").fill("5");
  await priceDrawer.getByTestId("price-effective-at").fill("2099-01-01T00:00");
  const [appendAgainReq] = await Promise.all([
    page.waitForRequest(
      (req) => req.url().endsWith("/admin/provider-model-groups/" + modelID + "/prices") && req.method() === "POST",
    ),
    priceDrawer.getByTestId("price-submit-append").click(),
  ]);
  const appendAgainBody = appendAgainReq.postDataJSON() as { base: Record<string, string> };
  expect(appendAgainBody.base.output_nanos).toBe("5000000000");
  await expect(priceDrawer.getByTestId("price-version")).toHaveCount(2);

  const twoPricesResp = await request.get("/admin/provider-models/" + modelID + "/prices", { headers });
  expect(twoPricesResp.ok()).toBeTruthy();
  const twoPrices = ((await twoPricesResp.json()).prices ?? []) as {
    id: number;
    base: Record<string, string>;
    rates: { amount_nanos: string }[];
  }[];
  expect(twoPrices).toHaveLength(2);
  const oldPrice = twoPrices.find((p) => p.id === firstPriceID);
  const newPrice = twoPrices.find((p) => p.id !== firstPriceID);
  expect(oldPrice).toBeTruthy();
  expect(newPrice).toBeTruthy();
  expect(oldPrice!.base.output_nanos).toBe("4000000000");
  expect(oldPrice!.base.input_nanos).toBe("75000000");
  expect(oldPrice!.rates[0].amount_nanos).toBe("8000000000");
  expect(newPrice!.base.output_nanos).toBe("5000000000");
  const secondPriceID = newPrice!.id;

  const oldRow = priceDrawer.locator('[data-testid="price-version"][data-price-id="' + firstPriceID + '"]');
  const newRow = priceDrawer.locator('[data-testid="price-version"][data-price-id="' + secondPriceID + '"]');
  await expect(oldRow.getByTestId("price-row-base")).toContainText("Output 4");
  await expect(newRow.getByTestId("price-row-base")).toContainText("Output 5");
  // 未来生效的快照不能标记为「当前生效」。
  await expect(oldRow.getByText("In effect")).toBeVisible();
  await expect(newRow.getByText("In effect")).toHaveCount(0);

  // 纠错：点旧快照进入纠错模式，effective_at/currency 只读，输出改为半价 2 并确认重算。
  await priceDrawer.getByTestId("price-row-correct-" + firstPriceID).click();
  await expect(priceDrawer.getByTestId("price-submit-correct")).toBeVisible();
  await expect(priceDrawer.getByTestId("price-row-delete-" + secondPriceID)).toBeDisabled();
  await expect(priceDrawer.getByTestId("price-effective-at")).toHaveJSProperty("readOnly", true);
  await expect(priceDrawer.getByTestId("price-currency-readonly")).toHaveJSProperty("readOnly", true);
  await expect(priceDrawer.getByTestId("price-currency-readonly")).toHaveValue("CNY");
  await expect(priceDrawer.getByTestId("price-base-output_nanos")).toHaveValue("4");
  await priceDrawer.getByTestId("price-base-output_nanos").fill("2");
  await priceDrawer.getByTestId("price-submit-correct").click();
  const correctDialog = page.getByRole("alertdialog");
  await expect(correctDialog).toContainText("All historical computed usage matched to it will be recalculated");
  const [correctReq] = await Promise.all([
    page.waitForRequest(
      (req) => req.url().endsWith("/admin/provider-model-groups/" + modelID + "/prices/" + firstPriceID + "/correct") && req.method() === "POST",
    ),
    correctDialog.getByRole("button", { name: "Confirm" }).click(),
  ]);
  const correctBody = correctReq.postDataJSON() as {
    peak_hours: string;
    base: Record<string, string>;
    rates: unknown[];
    currency?: string;
    effective_at?: string;
  };
  expect(correctBody.currency).toBeUndefined();
  expect(correctBody.effective_at).toBeUndefined();
  expect(correctBody.base).toEqual({
    input_nanos: "75000000",
    output_nanos: "2000000000",
    cache_read_nanos: "15000000",
    cache_write_nanos: "50000000",
  });
  expect(correctBody.rates).toEqual([
    { component: "output", period: "peak", context_min_tokens: 0, amount_nanos: "8000000000" },
  ]);
  expect(correctBody.peak_hours).toBe(firstPrice.peak_hours);
  await expect(
    page.getByText(
      /Price corrected: recalculated 1 historical usage row\(s\), skipped 0 upstream-reported row\(s\)/,
    ),
  ).toBeVisible();
  await expect(oldRow.getByTestId("price-row-base")).toContainText("Output 2");
  await expect(newRow.getByTestId("price-row-base")).toContainText("Output 5");

  const correctedResp = await request.get("/admin/provider-models/" + modelID + "/prices", { headers });
  expect(correctedResp.ok()).toBeTruthy();
  const correctedPrices = ((await correctedResp.json()).prices ?? []) as {
    id: number;
    base: Record<string, string>;
  }[];
  const correctedOld = correctedPrices.find((p) => p.id === firstPriceID);
  const untouchedNew = correctedPrices.find((p) => p.id === secondPriceID);
  expect(correctedOld!.base.output_nanos).toBe("2000000000");
  expect(untouchedNew!.base.output_nanos).toBe("5000000000");

  // 被用量引用的旧快照删除按钮禁用并说明原因；未产生用量的新快照仍可删除。
  const deleteOld = priceDrawer.getByTestId("price-row-delete-" + firstPriceID);
  await expect(deleteOld).toBeDisabled();
  await expect(deleteOld).toHaveAttribute("title", /referenced by usage/);
  await expect(priceDrawer.getByTestId("price-row-delete-" + secondPriceID)).toBeEnabled();
  // 服务端口径：直接删除被引用快照返回 409。
  const deleteResp = await request.delete("/admin/provider-model-groups/" + modelID + "/prices/" + firstPriceID, { headers });
  expect(deleteResp.status()).toBe(409);
});

test("edits billing calendar and currency rates", async ({ page, request }) => {
  await login(page);

  // 日历：把某天标记为节假日，刷新后保持。
  await page.getByRole("link", { name: "Billing calendar" }).click();
  await expect(page.getByRole("heading", { name: "Billing calendar" })).toBeVisible();

  // 固定用 2026 的日期：切换年份后按年取数据，刷新后仍停在该年。
  while ((await page.getByTestId("calendar-year").innerText()) !== "2026") {
    await page.getByRole("button", { name: "Next year" }).click();
  }

  const holiday = page.getByTestId("calendar-day-2026-01-01");
  await expect(holiday).toHaveAttribute("data-workday", "1");
  await expect(holiday).toHaveAttribute("data-registered", "0");
  await holiday.click();
  await expect(holiday).toHaveAttribute("data-workday", "0");
  await expect(holiday).toHaveAttribute("data-registered", "1");

  await page.reload();
  await expect(page.getByTestId("calendar-year")).toHaveText("2026");
  await expect(page.getByTestId("calendar-day-2026-01-01")).toHaveAttribute("data-workday", "0");
  await expect(page.getByTestId("calendar-day-2026-01-01")).toHaveAttribute("data-registered", "1");

  // 批量导入：YYYY-MM-DD,is_workday,note 每行一天。
  await page.getByRole("button", { name: "Bulk import" }).click();
  const importDrawer = page.getByRole("dialog", { name: "Bulk import" });
  await importDrawer.getByTestId("calendar-import-text").fill("2026-02-17,0,Spring Festival\n2026-02-22,1,Make-up workday");
  await expect(importDrawer.getByText("2 day(s) ready to import")).toBeVisible();
  await importDrawer.getByRole("button", { name: "Import" }).click();
  await expect(importDrawer).toHaveCount(0);
  await expect(page.getByTestId("calendar-day-2026-02-17")).toHaveAttribute("data-workday", "0");
  await expect(page.getByTestId("calendar-day-2026-02-22")).toHaveAttribute("data-workday", "1");

  // 服务端口径确认（2026-02-17 是周二，被登记为节假日）。
  const calendar = await request.get("/admin/billing-calendar?year=2026", { headers: { Authorization: "Bearer e2e-admin" } });
  expect(calendar.ok()).toBeTruthy();
  const days = (await calendar.json()).days as { date: string; is_workday: boolean; note: string }[];
  expect(days.find((d) => d.date === "2026-01-01")).toMatchObject({ is_workday: false });
  expect(days.find((d) => d.date === "2026-02-22")).toMatchObject({ is_workday: true, note: "Make-up workday" });

  // 汇率：新增 USD→CNY 7.1，列表出现，删除后消失。
  await page.getByRole("link", { name: "Currency rates" }).click();
  await expect(page.getByRole("heading", { name: "Currency rates" })).toBeVisible();
  await page.getByRole("button", { name: "New rate" }).click();
  const rateDrawer = page.getByRole("dialog", { name: "New rate" });
  await rateDrawer.getByTestId("rate-input").fill("7.1");
  await rateDrawer.getByRole("button", { name: "Save" }).click();
  await expect(rateDrawer).toHaveCount(0);
  await expect(page.getByTestId("rate-value").first()).toHaveText("7.1");

  const rates = await request.get("/admin/currency-rates?from=USD&to=CNY", { headers: { Authorization: "Bearer e2e-admin" } });
  expect(rates.ok()).toBeTruthy();
  const rateRows = (await rates.json()).rates as { id: number; rate_micros: number }[];
  expect(rateRows.some((r) => r.rate_micros === 7_100_000)).toBeTruthy();

  await page.getByTestId("rate-list").getByRole("button", { name: "Delete" }).first().click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Confirm" }).click();
  await expect(page.getByText("No rates for this pair")).toBeVisible();
});
