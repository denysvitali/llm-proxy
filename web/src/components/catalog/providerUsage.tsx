import type { ReactNode } from 'react'
import { Text } from '@mantine/core'
import { useQuery, type UseQueryResult } from '@tanstack/react-query'
import type { Overview } from '../../api'
import { dashboardQueries } from '../../queries'
import GrokUsageCard from '../GrokUsageCard'
import GrokUsageCompact, { GrokUsageLine } from '../GrokUsageCompact'
import ZcodeUsageCard from '../ZcodeUsageCard'
import MiniMaxUsageCard, { MiniMaxUsageCompact } from '../MiniMaxUsageCard'
import OpenDesignUsageCard, { OpenDesignUsageCompact } from '../OpenDesignUsageCard'
import ZaiUsageCard, { ZaiUsageCompact } from '../ZaiUsageCard'
import MiniMaxTokenPlanUsageCard, { MiniMaxTokenPlanUsageCompact } from '../MiniMaxTokenPlanUsageCard'
import DeepSeekUsageCard, { DeepSeekUsageCompact } from '../DeepSeekUsageCard'

// One configured provider usage view. Adding a provider means one query in
// queries.ts, its card component, and one entry below — pages only iterate.
export interface ProviderUsage {
  backend: string
  label: string
  // card is the full card on the Overview page.
  card: ReactNode
  // detail is shown in the provider drawer; strip on the provider grid card.
  detail: ReactNode
  strip?: ReactNode
}

// useProviderUsage observes every usage query (each enabled only when the
// overview reports it configured) and returns the configured views in a
// stable order.
export function useProviderUsage(overview?: Overview): ProviderUsage[] {
  const on = {
    grok: overview?.grokUsage.configured ?? false,
    zcode: overview?.zcodeUsage.configured ?? false,
    minimax: overview?.minimaxUsage?.configured ?? false,
    openDesign: overview?.openDesignUsage?.configured ?? false,
    zai: overview?.zaiUsage?.configured ?? false,
    minimaxTokenPlan: overview?.minimaxTokenPlanUsage?.configured ?? false,
    deepseek: overview?.deepseekUsage?.configured ?? false,
  }
  const grok = useQuery(dashboardQueries.grokUsage(on.grok))
  const zcode = useQuery(dashboardQueries.zcodeQuota(on.zcode))
  const minimax = useQuery(dashboardQueries.minimaxUsage(on.minimax))
  const openDesign = useQuery(dashboardQueries.openDesignUsage(on.openDesign))
  const zai = useQuery(dashboardQueries.zaiUsage(on.zai))
  const minimaxTokenPlan = useQuery(dashboardQueries.minimaxTokenPlanUsage(on.minimaxTokenPlan))
  const deepseek = useQuery(dashboardQueries.deepseekUsage(on.deepseek))

  const views: (ProviderUsage | false)[] = [
    on.grok && {
      backend: 'grok', label: 'Grok', card: <GrokUsageCard query={grok} />,
      detail: grok.data && <GrokUsageCompact usage={grok.data} />,
      strip: grok.data && <GrokUsageLine usage={grok.data} />,
    },
    on.zcode && { backend: 'zcode', label: 'ZCode', card: <ZcodeUsageCard query={zcode} />, detail: <ZcodeUsageCard query={zcode} /> },
    on.minimax && withStrip('minimax-code', 'MiniMax', <MiniMaxUsageCard query={minimax} />, minimax, 'MiniMax account',
      (usage) => <MiniMaxUsageCompact usage={usage} />),
    on.openDesign && withStrip('opendesign', 'Open Design', <OpenDesignUsageCard query={openDesign} />, openDesign, 'Open Design plan',
      (usage) => <OpenDesignUsageCompact usage={usage} />),
    on.zai && withStrip('zai', 'Z.ai', <ZaiUsageCard query={zai} />, zai, 'Z.ai plan', (usage) => <ZaiUsageCompact usage={usage} />),
    on.minimaxTokenPlan && withStrip('minimax-token-plan', 'MiniMax Token Plan', <MiniMaxTokenPlanUsageCard query={minimaxTokenPlan} />,
      minimaxTokenPlan, 'MiniMax Token Plan', (usage) => <MiniMaxTokenPlanUsageCompact usage={usage} />),
    on.deepseek && withStrip('deepseek', 'DeepSeek', <DeepSeekUsageCard query={deepseek} />, deepseek, 'DeepSeek balance',
      (usage) => <DeepSeekUsageCompact usage={usage} />),
  ]
  return views.filter((view): view is ProviderUsage => Boolean(view))
}

function withStrip<T>(backend: string, label: string, card: ReactNode, query: UseQueryResult<T, Error>, loading: string,
  compact: (usage: T) => ReactNode): ProviderUsage {
  const strip = query.data ? compact(query.data)
    : <Text size="xs" c="dimmed">{query.isPending ? `Loading ${loading}…` : 'Usage unavailable'}</Text>
  return { backend, label, card, detail: card, strip }
}

