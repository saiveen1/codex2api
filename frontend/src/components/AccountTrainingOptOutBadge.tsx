import { EyeOff } from 'lucide-react'
import { useTranslation } from 'react-i18next'
import { isNativeTrainingOptOutAccount } from '../lib/accountTrainingOptOut'
import type { AccountRow } from '../types'
import { cn } from '@/lib/utils'

const messages = {
  zh: {
    action: '关闭训练数据共享', pending: '处理中…',
    confirmedBadge: '训练共享：曾确认关闭', submittedBadge: '训练共享：关闭待确认', unknownBadge: '训练共享：未知',
    receiptHint: '已保存的回执，非实时状态', unknownHint: '没有可核实的回执，不代表已开启或关闭。',
    description: '此操作是此 ChatGPT 账号的账户级选择，不会删除历史数据，也不会影响其他账号。确认提交关闭训练数据共享？',
    confirmed: '上游明确确认此账号的训练数据共享已关闭。',
    submitted: '请求已提交，但无法确认训练数据共享已关闭。请在 ChatGPT 设置 → 数据控制中自行核实。',
    failed: '操作失败',
  },
  'zh-TW': {
    action: '關閉訓練資料共享', pending: '處理中…',
    confirmedBadge: '訓練共享：曾確認關閉', submittedBadge: '訓練共享：關閉待確認', unknownBadge: '訓練共享：未知',
    receiptHint: '已儲存的回執，非即時狀態', unknownHint: '沒有可核實的回執，不代表已開啟或關閉。',
    description: '此操作是此 ChatGPT 帳號的帳戶層級選擇，不會刪除歷史資料，也不會影響其他帳號。確認提交關閉訓練資料共享？',
    confirmed: '上游明確確認此帳號的訓練資料共享已關閉。',
    submitted: '請求已提交，但無法確認訓練資料共享已關閉。請在 ChatGPT 設定 → 資料控制中自行核實。',
    failed: '操作失敗',
  },
  en: {
    action: 'Turn off training data sharing', pending: 'Processing…',
    confirmedBadge: 'Training: previously confirmed off', submittedBadge: 'Training: opt-out unconfirmed', unknownBadge: 'Training: unknown',
    receiptHint: 'Saved receipt, not live status', unknownHint: 'No verified receipt; sharing may be on or off.',
    description: 'This is an account-level choice for this ChatGPT account. It does not delete historical data or affect other accounts. Submit the request to turn off training data sharing?',
    confirmed: 'The upstream service explicitly confirmed that training data sharing is off for this account.',
    submitted: 'The request was submitted, but we cannot confirm that training data sharing is off. Check ChatGPT Settings → Data Controls to verify.',
    failed: 'Operation failed',
  },
}

function trainingOptOutText(language: string | undefined) {
  return messages[language === 'zh-TW' ? 'zh-TW' : language === 'zh' ? 'zh' : 'en']
}

export function useAccountTrainingOptOutText() {
  return trainingOptOutText(useTranslation().i18n.resolvedLanguage)
}

export default function AccountTrainingOptOutBadge({ account }: { account: AccountRow }) {
  const { i18n } = useTranslation()
  const text = trainingOptOutText(i18n.resolvedLanguage)
  if (!isNativeTrainingOptOutAccount(account)) return null

  const receipt = account.training_opt_out_receipt
  const status = receipt?.status
  const label = status === 'confirmed' ? text.confirmedBadge : status === 'submitted' ? text.submittedBadge : text.unknownBadge
  const hint = receipt?.observed_at_ms
    ? `${text.receiptHint} · ${new Date(receipt.observed_at_ms).toLocaleString(i18n.resolvedLanguage)}`
    : text.unknownHint
  return (
    <span
      title={`${label} · ${hint}`}
      className={cn('inline-flex max-w-full items-center gap-1 rounded-md px-1.5 py-0.5 text-[10px] font-medium leading-tight',
        status === 'confirmed' ? 'bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
          : status === 'submitted' ? 'bg-amber-500/10 text-amber-800 dark:text-amber-300'
            : 'bg-muted text-muted-foreground')}
    >
      <EyeOff className="size-3 shrink-0" aria-hidden />
      {label}
    </span>
  )
}
