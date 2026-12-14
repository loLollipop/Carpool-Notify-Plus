import * as React from "react"
import { useTranslation } from "react-i18next"
import { History, Pencil, Trash2 } from "lucide-react"

import type { CustomerBenefitView } from "@/api/types"
import { Badge } from "@/components/ui/badge"
import { Button } from "@/components/ui/button"
import { Dialog, DialogContent, DialogHeader, DialogTitle } from "@/components/ui/dialog"
import { maskAmount } from "@/lib/amount-privacy"
import { ExtensionRevisionDialog } from "./ExtensionRevisionDialog"

function visibleYuan(cents: number, hidden: boolean) {
  return maskAmount(hidden, `¥${(cents / 100).toLocaleString("zh-CN", {
    minimumFractionDigits: 2, maximumFractionDigits: 2,
  })}`)
}

export function CustomerBenefitHistoryDialog({
  open,
  onOpenChange,
  history,
  amountsHidden,
  loading = false,
  error = false,
  onRetry,
}: {
  open: boolean
  onOpenChange: (open: boolean) => void
  history: CustomerBenefitView[]
  amountsHidden: boolean
  loading?: boolean
  error?: boolean
  onRetry?: () => void
}) {
  const { t } = useTranslation()
  const [revision, setRevision] = React.useState<{
    benefit: CustomerBenefitView
    mode: "edit" | "revoke"
  } | null>(null)

  return (
    <>
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent
        aria-describedby={undefined}
        className="flex max-h-[85dvh] flex-col gap-0 overflow-hidden p-0 sm:max-w-3xl"
      >
        <DialogHeader className="border-b bg-muted/20 px-6 py-5">
          <div className="flex items-center gap-3 pr-8">
            <span className="grid size-10 shrink-0 place-items-center rounded-lg border border-brand/15 bg-brand/10 text-brand">
              <History className="size-4.5" />
            </span>
            <div className="min-w-0">
              <DialogTitle>{t("goals.care.historyTitle")}</DialogTitle>
              <p className="mt-1 text-xs text-muted-foreground">
                {t("goals.care.historyCount", { count: history.length })}
              </p>
            </div>
          </div>
        </DialogHeader>

        {loading || error ? (
          <div className="grid min-h-48 place-items-center gap-3 p-8 text-center text-sm text-muted-foreground">
            <p>{t(error ? "common.loadFailed" : "common.loading")}</p>
            {error ? <Button variant="outline" onClick={onRetry}>{t("common.retry")}</Button> : null}
          </div>
        ) : history.length > 0 ? (
          <div className="min-h-0 flex-1 divide-y overflow-y-auto">
            {history.map((benefit) => {
              const contact =
                benefit.customer_email_snapshot || benefit.customer_wechat_snapshot || "-"
              return (
                <article
                  key={benefit.id}
                  className="grid gap-3 px-6 py-4 transition-colors hover:bg-muted/20 sm:grid-cols-[minmax(0,1.15fr)_minmax(0,1fr)_auto] sm:items-center"
                >
                  <div className="min-w-0">
                    <p className="truncate text-sm font-semibold" title={contact}>
                      {contact}
                    </p>
                    {benefit.customer_wechat_snapshot &&
                    benefit.customer_wechat_snapshot !== contact ? (
                      <p className="mt-1 truncate text-xs text-muted-foreground">
                        {benefit.customer_wechat_snapshot}
                      </p>
                    ) : null}
                  </div>

                  <div className="min-w-0">
                    <p className="truncate text-sm font-medium" title={benefit.benefit_name}>
                      {benefit.benefit_name}
                    </p>
                    <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                      {benefit.business_type === "plus" ? <Badge variant="brand">Plus</Badge> : null}
                      <Badge variant="outline" className="font-normal">
                        {t(`goals.care.benefitType.${benefit.benefit_type}`)}
                      </Badge>
                      <span className="text-[11px] tabular-nums text-muted-foreground">
                        {benefit.benefit_date}
                      </span>
                      {benefit.benefit_type === "extension" && benefit.extension_days > 0 ? (
                        <Badge variant="secondary" className="font-normal">
                          {t("goals.care.extensionRevision.daysValue", { days: benefit.extension_days })}
                        </Badge>
                      ) : null}
                      {benefit.extension_status ? (
                        <Badge
                          variant={benefit.extension_status === "active" ? "success" : "outline"}
                          className="font-normal"
                        >
                          {t(`goals.care.extensionRevision.status.${benefit.extension_status}`)}
                        </Badge>
                      ) : null}
                    </div>
                  </div>

                  <div className="flex items-center justify-between gap-3 sm:flex-col sm:items-end">
                    <Badge
                      variant={
                        benefit.outcome === "renewed"
                          ? "success"
                          : benefit.outcome === "partially_renewed"
                            ? "warning"
                            : benefit.outcome === "not_renewed"
                              ? "destructive"
                              : "secondary"
                      }
                    >
                      {t(`goals.care.outcome.${benefit.outcome}`)}
                    </Badge>
                    {benefit.outcome !== "pending" && benefit.expected_seat_count > 1 ? (
                      <p className="text-[10px] tabular-nums text-muted-foreground">
                        {t("goals.care.retainedSeats", {
                          renewed: benefit.renewed_seat_count,
                          expected: benefit.expected_seat_count,
                        })}
                      </p>
                    ) : null}
                    <div className="text-right text-[11px] leading-5 text-muted-foreground">
                      <p className="tabular-nums">
                        {t("goals.care.costValue", {
                          value: visibleYuan(benefit.actual_cost_cents, amountsHidden),
                        })}
                      </p>
                      <p className="tabular-nums">
                        {t("goals.care.perceivedValue", {
                          value: visibleYuan(benefit.perceived_value_cents, amountsHidden),
                        })}
                      </p>
                    </div>
                    {benefit.benefit_type === "extension" && benefit.extension_revisable ? (
                      <div className="flex max-w-full flex-wrap justify-end gap-2">
                        <Button
                          type="button"
                          size="sm"
                          variant="outline"
                          aria-label={t("goals.care.extensionRevision.edit")}
                          onClick={() => setRevision({ benefit, mode: "edit" })}
                        >
                          <Pencil className="size-3.5" />
                          {t("goals.care.extensionRevision.edit")}
                        </Button>
                        <Button
                          type="button"
                          size="sm"
                          variant="destructive"
                          aria-label={t("goals.care.extensionRevision.revoke")}
                          onClick={() => setRevision({ benefit, mode: "revoke" })}
                        >
                          <Trash2 className="size-3.5" />
                          {t("goals.care.extensionRevision.revoke")}
                        </Button>
                      </div>
                    ) : null}
                  </div>

                  {benefit.extension_revision_reason ? (
                    <div className="rounded-md border border-dashed px-3 py-2 text-xs leading-5 text-muted-foreground sm:col-span-3">
                      <p>
                        {t("goals.care.extensionRevision.revisionReason", {
                          reason: benefit.extension_revision_reason,
                        })}
                      </p>
                      {benefit.extension_revised_at ? (
                        <p className="mt-0.5 tabular-nums">
                          {t("goals.care.extensionRevision.revisedAt", {
                            time: new Date(benefit.extension_revised_at).toLocaleString(),
                          })}
                        </p>
                      ) : null}
                      {benefit.replacement_benefit_id ? (
                        <p>
                          {t("goals.care.extensionRevision.replacement", {
                            id: benefit.replacement_benefit_id,
                          })}
                        </p>
                      ) : null}
                    </div>
                  ) : null}
                  {benefit.note ? (
                    <p className="rounded-md bg-muted/45 px-3 py-2 text-xs leading-5 whitespace-pre-wrap text-muted-foreground sm:col-span-3">
                      {benefit.note}
                    </p>
                  ) : null}
                </article>
              )
            })}
          </div>
        ) : (
          <div className="grid min-h-64 place-items-center p-8 text-center">
            <div>
              <span className="mx-auto grid size-11 place-items-center rounded-full bg-muted text-muted-foreground">
                <History className="size-5" />
              </span>
              <p className="mt-3 text-sm text-muted-foreground">
                {t("goals.care.historyEmpty")}
              </p>
            </div>
          </div>
        )}
      </DialogContent>
    </Dialog>
    <ExtensionRevisionDialog
      key={`${revision?.benefit.id ?? "closed"}-${revision?.mode ?? "edit"}`}
      benefit={revision?.benefit ?? null}
      mode={revision?.mode ?? "edit"}
      onOpenChange={(nextOpen) => {
        if (!nextOpen) setRevision(null)
      }}
    />
    </>
  )
}
