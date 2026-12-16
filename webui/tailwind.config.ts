import type { Config } from "tailwindcss";

// 调色板接 CSS 变量：亮/暗两套值在 globals.css 的 :root 与 :root.dark 里定义。
const v = (name: string) => `rgb(var(--${name}) / <alpha-value>)`;
const shade = (family: string, steps: number[]) =>
  Object.fromEntries(steps.map((s) => [String(s), v(`${family}-${s}`)]));

export default {
  content: ["./index.html", "./src/**/*.{ts,tsx}"],
  darkMode: "class",
  theme: {
    extend: {
      colors: {
        border: "hsl(214 32% 91%)",
        muted: "hsl(210 40% 96%)",
        primary: "hsl(221 83% 53%)",
        slate: shade("slate", [50, 100, 200, 300, 400, 500, 600, 700, 800, 900]),
        blue: shade("blue", [50, 100, 200, 300, 400, 500, 600, 700, 800]),
        red: shade("red", [50, 100, 200, 300, 400, 500, 600, 700, 800]),
        amber: shade("amber", [50, 100, 200, 300, 400, 500, 600, 700, 800]),
        emerald: shade("emerald", [50, 100, 200, 300, 400, 500, 600, 700, 800]),
        rose: shade("rose", [50, 100, 200, 300, 400, 500, 600, 700, 800]),
        white: v("c-white"),
        surface: v("surface"),
        "surface-muted": v("surface-muted"),
        "surface-raised": v("surface-raised"),
        "surface-overlay": v("surface-overlay"),
        line: v("border-subtle"),
        "line-strong": v("border-strong"),
        scrim: v("scrim"),
        code: v("code-bg"),
        "on-accent": v("c-on-accent"),
      },
    },
  },
  plugins: [],
} satisfies Config;
