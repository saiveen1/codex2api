import { useTranslation } from "react-i18next";
import { useToast } from "../hooks/useToast";
import { copyTextToClipboard } from "../utils/copyTextToClipboard";
import { Button } from "@/components/ui/button";
import Modal from "./Modal";

export default function BatchNotUpdatedModal({ ids, onClose }: { ids: number[]; onClose: () => void }) {
  const { t } = useTranslation();
  const { showToast } = useToast();
  const title = t("accounts.batchNotUpdated", { count: ids.length });

  return (
    <Modal show={ids.length > 0} title={title} onClose={onClose} footer={<>
      <Button variant="outline" onClick={async () => {
        try { await copyTextToClipboard(ids.join("\n")); showToast(t("common.copied")); }
        catch { showToast(t("common.copyFailed"), "error"); }
      }}>{t("common.copy")}</Button>
      <Button onClick={onClose}>{t("common.close")}</Button>
    </>}>
      <p className="mb-2 text-sm text-muted-foreground">{t("accounts.batchNotUpdatedHint")}</p>
      <textarea readOnly aria-label={title}
        className="min-h-28 w-full rounded-md border bg-muted/20 p-2 font-mono text-sm" value={ids.join("\n")} />
    </Modal>
  );
}
