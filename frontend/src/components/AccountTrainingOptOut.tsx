import { useSyncExternalStore } from 'react'
import { useTranslation } from 'react-i18next'
import { useConfirmDialog } from '../hooks/useConfirmDialog'
import { useToast } from '../hooks/useToast'
import { canOptOutAccountTraining, isTrainingOptOutPending, optOutAccountTraining, subscribeTrainingOptOut } from '../lib/accountTrainingOptOut'
import type { AccountRow } from '../types'
import { getErrorMessage } from '../utils/error'
import { AccountDetailSection } from './AccountDetailContent'
import { Button } from './ui/button'

const messages = {
  zh: {
    title: 'ChatGPT 训练数据共享', action: '关闭训练数据共享', pending: '处理中…',
    description: '此操作是此 ChatGPT 账号的账户级选择，不会删除历史数据，也不会影响其他账号。确认提交关闭训练数据共享？',
    confirmed: '上游明确确认此账号的训练数据共享已关闭。',
    submitted: '请求已提交，但无法确认训练数据共享已关闭。请在 ChatGPT 设置 → 数据控制中自行核实。',
    failed: '操作失败',
  },
  'zh-TW': {
    title: 'ChatGPT 訓練資料共享', action: '關閉訓練資料共享', pending: '處理中…',
    description: '此操作是此 ChatGPT 帳號的帳戶層級選擇，不會刪除歷史資料，也不會影響其他帳號。確認提交關閉訓練資料共享？',
    confirmed: '上游明確確認此帳號的訓練資料共享已關閉。',
    submitted: '請求已提交，但無法確認訓練資料共享已關閉。請在 ChatGPT 設定 → 資料控制中自行核實。',
    failed: '操作失敗',
  },
  en: {
    title: 'ChatGPT training data sharing', action: 'Turn off training data sharing', pending: 'Processing…',
    description: 'This is an account-level choice for this ChatGPT account. It does not delete historical data or affect other accounts. Submit the request to turn off training data sharing?',
    confirmed: 'The upstream service explicitly confirmed that training data sharing is off for this account.',
    submitted: 'The request was submitted, but we cannot confirm that training data sharing is off. Check ChatGPT Settings → Data Controls to verify.',
    failed: 'Operation failed',
  },
}

export default function AccountTrainingOptOut({ account }: { account: AccountRow }) {
  const { i18n } = useTranslation()
  const { confirm, confirmDialog } = useConfirmDialog()
  const { showToast } = useToast()
  const busy = useSyncExternalStore(subscribeTrainingOptOut, () => isTrainingOptOutPending(account.id))
  const text = messages[i18n.resolvedLanguage === 'zh-TW' ? 'zh-TW' : i18n.resolvedLanguage === 'zh' ? 'zh' : 'en']
  if (!canOptOutAccountTraining(account)) return null

  async function run() {
    try {
      const status = await optOutAccountTraining(account.id, () => confirm({
        title: text.action,
        description: <><strong>{account.email || account.name || `#${account.id}`} (ID {account.id})</strong><br />{text.description}</>,
        confirmText: text.action,
      }))
      if (status === 'confirmed') showToast(text.confirmed)
      if (status === 'submitted') showToast(text.submitted, 'info', 9000)
    } catch (error) {
      showToast(`${text.failed}: ${getErrorMessage(error)}`, 'error', 9000)
    }
  }

  return <AccountDetailSection title={text.title}>
    <Button type="button" variant="outline" size="sm" disabled={busy} onClick={() => void run()}>
      {busy ? text.pending : text.action}
    </Button>
    {confirmDialog}
  </AccountDetailSection>
}
