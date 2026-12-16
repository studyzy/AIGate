import { useQueryClient } from "@tanstack/react-query";
import { useState } from "react";

import type { Credential, ProviderModel } from "@/api/types";
import { Drawer } from "@/components/ui/Overlay";
import { Button, ErrorText, Field, Input, Select } from "@/components/ui/primitives";
import { useI18n } from "@/i18n";
import { api } from "@/lib/api";

/** VariantDrawer 只编辑单条凭据变体：凭据、上游地址与启停；模型级字段在模型组抽屉里改。 */
export function VariantDrawer({
  model,
  credentials,
  noCredentialAvailable = true,
  onClose,
}: {
  model: ProviderModel;
  credentials: Credential[];
  noCredentialAvailable?: boolean;
  onClose: () => void;
}) {
  const { t } = useI18n();
  const client = useQueryClient();
  const [credentialID, setCredentialID] = useState(model.credential_id);
  const [url, setUrl] = useState(model.url);
  const [enabled, setEnabled] = useState(model.enabled);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const currentInList = credentials.some((c) => c.id === model.credential_id);

  async function submit() {
    setError("");
    setBusy(true);
    try {
      await api("/admin/provider-models/" + model.id, {
        method: "PUT",
        body: JSON.stringify({ credential_id: credentialID, url, enabled }),
      });
      await client.invalidateQueries({ queryKey: ["provider-models"] });
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  return (
    <Drawer
      open
      title={t("model.variantEdit")}
      onClose={onClose}
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>{t("common.cancel")}</Button>
          <Button onClick={() => void submit()} disabled={busy}>{t("common.save")}</Button>
        </>
      }
    >
      <div className="space-y-3">
        <Field label={t("model.credential")}>
          <Select
            value={String(credentialID)}
            onChange={(e) => setCredentialID(Number(e.target.value))}
            data-testid="variant-credential"
          >
            {model.credential_id === 0 || noCredentialAvailable ? (
              <option value="0">{t("provider.noCredential")}</option>
            ) : null}
            {credentials.map((c) => (
              <option key={c.id} value={String(c.id)}>
                {c.name}
              </option>
            ))}
            {model.credential_id > 0 && !currentInList ? (
              <option value={String(model.credential_id)}>#{model.credential_id}</option>
            ) : null}
          </Select>
        </Field>
        <Field label={t("model.url")}>
          <Input value={url} onChange={(e) => setUrl(e.target.value)} data-testid="variant-url" />
        </Field>
        <label className="flex items-center gap-2 text-sm">
          <input
            type="checkbox"
            checked={enabled}
            onChange={(e) => setEnabled(e.target.checked)}
            data-testid="variant-enabled"
          />
          {t("common.enabled")}
        </label>
        {error ? <ErrorText>{error}</ErrorText> : null}
      </div>
    </Drawer>
  );
}
