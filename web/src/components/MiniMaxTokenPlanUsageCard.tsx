import { Group, Stack, Text } from '@mantine/core'
import type { UseQueryResult } from '@tanstack/react-query'
import type { MiniMaxQuotaWindow, MiniMaxTokenPlanUsage } from '../api'
import { QuotaWindow, VideoQuota } from './MiniMaxUsageCard'
import UsageCardShell from './UsageCardShell'

export default function MiniMaxTokenPlanUsageCard({ query }: { query: UseQueryResult<MiniMaxTokenPlanUsage, Error> }) {
  const usage = query.data
  const quota = usage?.quota
  return (
    <UsageCardShell title="MiniMax Token Plan" ariaLabel="MiniMax Token Plan" subtitle="Plan quota"
      isFetching={query.isFetching} isPending={query.isPending} hasData={!!usage} error={query.error} updated={usage?.fetchedAt}>
      {usage ? quota ? <Stack gap="sm">
        <QuotaWindow label="5-hour quota" quota={quota.five_hour} />
        <QuotaWindow label="Weekly quota" quota={quota.weekly} />
        {quota.video && <VideoQuota quota={quota.video} />}
      </Stack> : <Text size="sm" component="div" className="usage-card-empty">No Token Plan quota reported.</Text> : null}
    </UsageCardShell>
  )
}

export function MiniMaxTokenPlanUsageCompact({ usage }: { usage: MiniMaxTokenPlanUsage }) {
  if (!usage.quota) return <Text size="xs" c="dimmed">No Token Plan quota</Text>
  return <Stack gap={6} miw={0}>
    <CompactWindow label="5-hour" quota={usage.quota.five_hour} />
    <CompactWindow label="Weekly" quota={usage.quota.weekly} />
  </Stack>
}

function CompactWindow({ label, quota }: { label: string; quota: MiniMaxQuotaWindow }) {
  const value = quota.remaining_percent
  const text = quota.unlimited ? 'Unlimited'
    : value != null && Number.isFinite(value) ? `${value.toLocaleString(undefined, { maximumFractionDigits: 1 })}% remaining` : 'Not reported'
  return <Group justify="space-between" gap="xs" wrap="nowrap">
    <Text size="xs" c="dimmed">{label}</Text>
    <Text size="sm" fw={600} style={{ fontVariantNumeric: 'tabular-nums' }}>{text}</Text>
  </Group>
}
