import { expect, test } from "@playwright/test";

import { login } from "./helpers";

test("switches theme to dark, persists it, and applies before first paint", async ({ page }) => {
  await login(page);
  await page.getByLabel("Theme").selectOption("dark");
  await expect(page.locator("html")).toHaveClass(/dark/);
  const bg = await page.evaluate(() => getComputedStyle(document.body).backgroundColor);
  expect(bg).toBe("rgb(21, 21, 23)");

  await page.reload();
  await expect(page.locator("html")).toHaveClass(/dark/);

  // 显式暗色优先于系统亮色：首屏（React 挂载前）也应已生效。
  await page.addInitScript(() => localStorage.setItem("aigate.ui.theme", "dark"));
  await page.emulateMedia({ colorScheme: "light" });
  await page.goto("/ui/");
  await expect(page.locator("html")).toHaveClass(/dark/);
});

test("system theme follows prefers-color-scheme", async ({ page }) => {
  await page.emulateMedia({ colorScheme: "dark" });
  await login(page);
  const select = page.getByLabel("Theme");
  await expect(select).toHaveValue("system");
  await expect(page.locator("html")).toHaveClass(/dark/);

  await page.emulateMedia({ colorScheme: "light" });
  await expect(page.locator("html")).not.toHaveClass(/dark/);
});
