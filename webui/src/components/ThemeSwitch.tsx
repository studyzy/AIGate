import { useI18n } from "@/i18n";
import { useTheme, type Theme } from "@/theme";

export function ThemeSwitch() {
  const { pref, setTheme } = useTheme();
  const { t } = useI18n();
  return (
    <label className="flex items-center gap-2 text-sm text-slate-600">
      <span className="sr-only">{t("theme.label")}</span>
      <select
        aria-label={t("theme.label")}
        className="rounded-md border border-line-strong bg-surface px-2 py-1 text-sm"
        value={pref}
        onChange={(e) => setTheme(e.target.value as Theme)}
      >
        <option value="system">{t("theme.system")}</option>
        <option value="light">{t("theme.light")}</option>
        <option value="dark">{t("theme.dark")}</option>
      </select>
    </label>
  );
}
