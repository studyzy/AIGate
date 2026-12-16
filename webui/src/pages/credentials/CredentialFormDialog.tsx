import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import type { Credential, SecretItem } from "@/api/types";
import { useModalA11y } from "@/components/ui/useModalA11y";
import { Button, ErrorText, Field, Input } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";

export function CredentialFormDialog({
  credential,
  onClose,
  onSaved,
}: {
  credential: Credential | null;
  onClose: () => void;
  onSaved?: (credential: Credential) => void;
}) {
  const { t } = useI18n();
  const client = useQueryClient();
  const isEdit = credential !== null;
  const headerSecret = credential?.secrets.find((s) => (s.location || "header") === "header");
  const [name, setName] = useState(credential?.name ?? "");
  const [apiKey, setApiKey] = useState(headerSecret?.value ?? "");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const panelRef = useModalA11y<HTMLDivElement>(true, onClose);

  async function submit() {
    setError("");
    const trimmedName = name.trim();
    if (trimmedName === "") {
      setError(t("credential.nameRequired"));
      return;
    }
    if (!isEdit && apiKey.trim() === "") {
      setError(t("credential.apiKeyRequired"));
      return;
    }
    const secrets: SecretItem[] | undefined =
      apiKey.trim() === "" ? undefined : [{ key: headerSecret?.key || "api_key", value: apiKey, location: "header" }];
    const body: Record<string, unknown> = { name: trimmedName };
    if (secrets) body.secrets = secrets;
    setBusy(true);
    try {
      const saved = isEdit
        ? await api<Credential>("/admin/credentials/" + credential.id, { method: "PUT", body: JSON.stringify(body) })
        : await api<Credential>("/admin/credentials", {
            method: "POST",
            body: JSON.stringify({ ...body, secrets, enabled: true }),
          });
      await client.invalidateQueries({ queryKey: ["credentials"] });
      onSaved?.(saved);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="fixed inset-0 z-50 flex items-center justify-center bg-slate-900/40">
      <div
        ref={panelRef}
        role="dialog"
        aria-modal="true"
        aria-label={isEdit ? t("credential.edit") : t("credential.new")}
        tabIndex={-1}
        className="w-full max-w-md rounded-xl bg-white p-5 shadow-xl outline-none"
      >
        <h2 className="text-base font-semibold">{isEdit ? t("credential.edit") : t("credential.new")}</h2>
        <div className="mt-4 space-y-3">
          <Field label={t("credential.name")}>
            <Input value={name} onChange={(e) => setName(e.target.value)} data-testid="credential-name" />
          </Field>
          <Field label={t("credential.apiKey")}>
            <Input
              type="password"
              value={apiKey}
              onChange={(e) => setApiKey(e.target.value)}
              placeholder={t("credential.apiKeyPlaceholder")}
              data-testid="credential-api-key"
            />
          </Field>
          {isEdit ? <p className="text-xs text-slate-500">{t("credential.apiKeyEditHint")}</p> : null}
          {error ? <ErrorText>{error}</ErrorText> : null}
        </div>
        <div className="mt-5 flex justify-end gap-2">
          <Button variant="secondary" onClick={onClose}>{t("common.cancel")}</Button>
          <Button onClick={() => void submit()} disabled={busy}>
            {isEdit ? t("common.save") : t("common.create")}
          </Button>
        </div>
      </div>
    </div>
  );
}
