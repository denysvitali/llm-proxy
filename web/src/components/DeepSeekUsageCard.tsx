import { Box, Group, Stack, Text } from '@mantine/core'
import type { UseQueryResult } from '@tanstack/react-query'
import type { DeepSeekBalance, DeepSeekUsage } from '../api'
import UsageCardShell from './UsageCardShell'

export default function DeepSeekUsageCard({ query }: { query: UseQueryResult<DeepSeekUsage, Error> }) {
  const usage = query.data
  return (
    <UsageCardShell title="DeepSeek" ariaLabel="DeepSeek balance" subtitle="Pay-as-you-go balance"
      isFetching={query.isFetching} isPending={query.isPending} hasData={!!usage} error={query.error} updated={usage?.fetchedAt}>
      {usage ? <Stack gap="sm">
        {usage.balances.length ? usage.balances.map((balance) => (
          <Box key={balance.currency} className="usage-card-balance">
            <Text size="xs" c="dimmed" fw={500}>{balance.currency} balance</Text>
            <Text fz={26} fw={700} lh={1.3} style={{ fontVariantNumeric: 'tabular-nums' }}>{money(balance.total, balance.currency)}</Text>
            <Text size="xs" c="dimmed" style={{ fontVariantNumeric: 'tabular-nums' }}>
              {money(balance.toppedUp, balance.currency)} topped up · {money(balance.granted, balance.currency)} granted
            </Text>
          </Box>
        )) : <Text size="sm" component="div" className="usage-card-empty">No balance reported.</Text>}
        {!usage.available && <Text size="sm" c="red">Balance cannot pay for API calls; top up to continue.</Text>}
      </Stack> : null}
    </UsageCardShell>
  )
}

export function DeepSeekUsageCompact({ usage }: { usage: DeepSeekUsage }) {
  if (!usage.balances.length) return <Text size="xs" c="dimmed">No balance reported</Text>
  return <Stack gap={6} miw={0}>
    {usage.balances.map((balance: DeepSeekBalance) => (
      <Group key={balance.currency} justify="space-between" gap="xs" wrap="nowrap">
        <Text size="xs" c="dimmed">Balance</Text>
        <Text size="sm" fw={600} c={usage.available ? undefined : 'red'} style={{ fontVariantNumeric: 'tabular-nums' }}>
          {money(balance.total, balance.currency)}
        </Text>
      </Group>
    ))}
  </Stack>
}

// DeepSeek reports decimal strings in CNY or USD.
function money(amount: string, currency: string) {
  const value = amount.trim() === '' ? Number.NaN : Number(amount)
  if (!Number.isFinite(value)) return 'Not reported'
  try {
    return value.toLocaleString(undefined, { style: 'currency', currency, minimumFractionDigits: 2, maximumFractionDigits: 2 })
  } catch {
    return `${value.toFixed(2)} ${currency}`
  }
}
