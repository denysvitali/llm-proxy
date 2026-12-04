import { lazy, Suspense, useMemo, useState } from 'react'
import {
  Alert,
  Box,
  Button,
  Drawer,
  Group,
  Loader,
  Select,
  Stack,
  Text,
} from '@mantine/core'
import { useMediaQuery } from '@mantine/hooks'
import { IconCircleCheck, IconSearchOff, IconServerOff } from '@tabler/icons-react'
import { useQuery } from '@tanstack/react-query'
import { dashboardQueries } from '../queries'
import { fmtInt } from '../format'
import { useChartPalette } from '../palette'
import UptimeBadge from '../components/UptimeBadge'
import SearchInput from '../components/SearchInput'
import { PageHeader } from '../components/PageHeader'
import { EmptyState } from '../components/EmptyState'
import { providerSegments, healthState } from '../lib/stats'
import ProviderCard from '../components/catalog/ProviderCard'
import { CatalogSummary } from '../components/catalog/CatalogSummary'
import { emptyProviderUsage, indexProviderRouteCounts, indexProviderUsage, statsStateOf, type StatsState } from '../components/catalog/providerData'
import { Fade } from '../App'
import './catalog.css'

const ProviderDetail = lazy(() => import('../components/catalog/ProviderDetail'))

export default function ProvidersPage() {
  const overview = useQuery(dashboardQueries.overview())
  const stats = useQuery(dashboardQueries.stats())
  const grokUsage = useQuery(dashboardQueries.grokUsage(overview.data?.grokUsage.configured ?? false))
  const minimaxEnabled = overview.data?.minimaxUsage?.configured ?? false
  const minimaxUsage = useQuery(dashboardQueries.minimaxUsage(minimaxEnabled))
  const openDesignEnabled = overview.data?.openDesignUsage?.configured ?? false
  const openDesignUsage = useQuery(dashboardQueries.openDesignUsage(openDesignEnabled))
  const zaiEnabled = overview.data?.zaiUsage?.configured ?? false
  const zaiUsage = useQuery(dashboardQueries.zaiUsage(zaiEnabled))
  const minimaxTokenPlanEnabled = overview.data?.minimaxTokenPlanUsage?.configured ?? false
  const minimaxTokenPlanUsage = useQuery(dashboardQueries.minimaxTokenPlanUsage(minimaxTokenPlanEnabled))
  const palette = useChartPalette()
  const mobile = useMediaQuery('(max-width: 48em)') ?? false
  const [search, setSearch] = useState('')
  const [healthFilter, setHealthFilter] = useState('all')
  const [sort, setSort] = useState('name')
  const [selectedName, setSelectedName] = useState<string | null>(null)
  const [historyRange, setHistoryRange] = useState('24h')
  const backends = useMemo(() => overview.data?.backends ?? [], [overview.data?.backends])
  const models = useMemo(() => stats.data?.models ?? [], [stats.data?.models])
  const routeCounts = useMemo(() => indexProviderRouteCounts(overview.data?.routes), [overview.data?.routes])
  const usageIndex = useMemo(() => indexProviderUsage(models), [models])
  const statsState: StatsState = statsStateOf(stats)
  const segments = useMemo(() => new Map(providerSegments(models, palette.series)), [models, palette.series])
  const providers = useMemo(
    () =>
      backends.map((backend) => {
        const { models: providerModels, aggregate } = usageIndex.get(backend.name) ?? emptyProviderUsage()
        const health = statsState === 'ready' ? healthState(aggregate.requests, aggregate.uptime) : 'unknown'
        const attention =
          !backend.catalogOK ||
          (!backend.hasKey && !backend.authConfigured) ||
          health === 'degraded' ||
          health === 'unhealthy'
        return { backend, models: providerModels, aggregate, health, attention }
      }),
    [backends, usageIndex, statsState],
  )
  const needle = search.trim().toLowerCase()
  const activeFilter = statsState === 'ready' ? healthFilter : 'all'
  const visible = useMemo(
    () =>
      providers
        .filter(({ backend, health, attention }) => {
          const matchesSearch =
            !needle ||
            [backend.name, backend.host, ...(backend.models ?? [])].some((value) =>
              value.toLowerCase().includes(needle),
            )
          return (
            matchesSearch &&
            (activeFilter === 'all' ||
              (activeFilter === 'attention'
                ? attention
                : activeFilter === 'enabled'
                  ? backend.enabled
                  : health === activeFilter))
          )
        })
        .sort((a, b) =>
          sort === 'traffic' && statsState === 'ready'
            ? b.aggregate.requests - a.aggregate.requests
            : sort === 'attention'
              ? Number(b.attention) - Number(a.attention) || a.backend.name.localeCompare(b.backend.name)
              : a.backend.name.localeCompare(b.backend.name),
        ),
    [providers, needle, activeFilter, sort, statsState],
  )
  const selected = providers.find(({ backend }) => backend.name === selectedName) ?? null
  const history = useQuery(dashboardQueries.backendSeries(selected?.backend.name ?? null, historyRange))
  const configured = backends.length
  const enabled = backends.filter((backend) => backend.enabled).length
  const healthy = providers.filter((provider) => provider.health === 'healthy').length
  const attention = providers.filter((provider) => provider.attention).length
  const idle = providers.filter((provider) => provider.health === 'no-traffic').length
  const missingAuth = backends.filter((backend) => !backend.hasKey && !backend.authConfigured).length
  return (
    <Fade pending={overview.isPending || stats.isPending}>
      <Stack gap="lg" className="providers-page">
        <PageHeader title="Providers" subtitle="Connections, health, and account usage across your gateway." />
        {overview.isPending ? (
          <Group justify="center" py="xl" role="status">
            <Loader size="sm" />
            <Text size="sm">Loading providers…</Text>
          </Group>
        ) : overview.isError ? (
          <Alert color="red" title="Couldn't load providers">
            <Text size="sm">{overview.error.message}</Text>
            <Button variant="light" mih={44} mt="sm" onClick={() => overview.refetch()}>
              Retry
            </Button>
          </Alert>
        ) : backends.length === 0 ? (
          <EmptyState
            icon={<IconServerOff size={24} />}
            title="No providers configured"
            hint="Add a backend to the proxy config and it will appear here."
          />
        ) : (
          <>
            <section aria-label="Connection overview">
            <CatalogSummary label="Provider summary" items={[
              { label: 'Providers', value: fmtInt(configured), hint: `${enabled} enabled` },
              { label: 'Healthy', value: statsState === 'ready' ? fmtInt(healthy) : '—', hint: 'From recorded requests' },
              { label: 'Needs attention', value: statsState === 'ready' ? fmtInt(attention) : '—', hint: `${missingAuth} missing authentication`, attention: attention > 0 },
              { label: 'Awaiting traffic', value: statsState === 'ready' ? fmtInt(idle) : '—', hint: statsState === 'ready' ? 'No requests recorded' : 'Stats unavailable' },
            ]} />
            </section>
            {statsState !== 'ready' && (
              <Alert
                color="gray"
                title={statsState === 'loading' ? 'Loading request stats…' : 'Request stats unavailable'}
              >
                {statsState === 'loading'
                  ? 'Health and traffic totals appear once stats finish loading.'
                  : 'Health and traffic totals are unavailable right now. Provider configuration is still current.'}
                {statsState === 'unavailable' && (
                  <Button variant="subtle" size="xs" mih={44} onClick={() => stats.refetch()}>
                    Retry statistics
                  </Button>
                )}
              </Alert>
            )}
            <Stack gap="sm">
              <div className="catalog-provider-toolbar">
                <SearchInput
                  label="Search providers"
                  placeholder="Search providers, hosts, or models…"
                  value={search}
                  onChange={setSearch}
                />
                <Select
                  aria-label="Filter provider health"
                  value={healthFilter}
                  allowDeselect={false}
                  disabled={statsState !== 'ready'}
                  onChange={(value) => setHealthFilter(value ?? 'all')}
                  data={[
                    { value: 'all', label: 'All providers' },
                    { value: 'attention', label: 'Needs attention' },
                    { value: 'healthy', label: 'Healthy' },
                    { value: 'no-traffic', label: 'No traffic' },
                    { value: 'enabled', label: 'Enabled' },
                  ]}
                />
                <Select
                  aria-label="Sort providers"
                  value={sort}
                  allowDeselect={false}
                  onChange={(value) => setSort(value ?? 'name')}
                  data={[
                    { value: 'name', label: 'Name A–Z' },
                    { value: 'attention', label: 'Attention first' },
                    { value: 'traffic', label: 'Most requests', disabled: statsState !== 'ready' },
                  ]}
                />
              </div>
              <Group justify="space-between" gap="xs" className="catalog-provider-count">
                <Text size="xs" c="dimmed" aria-live="polite" className="tabular">
                  {visible.length} of {configured} providers
                </Text>
                <Text size="xs" c="dimmed" className="catalog-health-note">
                  <IconCircleCheck size={13} aria-hidden />
                  Health from recorded requests
                </Text>
              </Group>
            </Stack>
            {visible.length === 0 ? (
              <Stack align="center" gap="xs">
                <EmptyState
                  icon={<IconSearchOff size={24} />}
                  title="No matching providers"
                  hint="Try another name or choose a different health filter."
                />
                <Button
                  variant="light"
                  mih={44}
                  onClick={() => {
                    setSearch('')
                    setHealthFilter('all')
                  }}
                >
                  Clear filters
                </Button>
              </Stack>
            ) : (
              <div className="catalog-provider-list">
                {visible.map(({ backend, aggregate }) => (
                  <ProviderCard
                    key={backend.name}
                    backend={backend}
                    aggregate={aggregate}
                    routeCount={routeCounts.get(backend.name) ?? 0}
                    segments={segments.get(backend.name) ?? []}
                    statsState={statsState}
                    grokUsage={backend.name === 'grok' ? grokUsage.data : undefined}
                    minimaxUsageQuery={
                      backend.name === 'minimax-code' && minimaxEnabled ? minimaxUsage : undefined
                    }
                    openDesignUsageQuery={
                      backend.name === 'opendesign' && openDesignEnabled ? openDesignUsage : undefined
                    }
                    zaiUsageQuery={backend.name === 'zai' && zaiEnabled ? zaiUsage : undefined}
                    minimaxTokenPlanUsageQuery={
                      backend.name === 'minimax-token-plan' && minimaxTokenPlanEnabled ? minimaxTokenPlanUsage : undefined
                    }
                    onInspect={() => setSelectedName(backend.name)}
                  />
                ))}
              </div>
            )}
          </>
        )}
      </Stack>
      <Drawer
        opened={!!selected}
        onClose={() => setSelectedName(null)}
        position="right"
        size={mobile ? '100%' : 680}
        className="catalog-detail-drawer"
        closeButtonProps={{ ...{ 'data-autofocus': true }, 'aria-label': 'Close provider details', size: 44 }}
        styles={{ title: { minWidth: 0, flex: 1 }, close: { flexShrink: 0 } }}
        title={
          selected && (
            <Box miw={0}>
              <Text size="xs" c="dimmed">
                Provider / Connection details
              </Text>
              <Group gap="sm" mt={5}>
                <Text fw={700} className="catalog-model-name">
                  {selected.backend.name}
                </Text>
                <UptimeBadge
                  uptime={statsState === 'ready' ? selected.aggregate.uptime : NaN}
                  requests={statsState === 'ready' ? selected.aggregate.requests : NaN}
                />
              </Group>
            </Box>
          )
        }
      >
        {selected && (
          <Suspense fallback={(
            <Group justify="center" py="xl" role="status" aria-label="Loading provider details">
              <Loader size="sm" />
            </Group>
          )}>
            <ProviderDetail
              backend={selected.backend}
              routes={(overview.data?.routes ?? []).filter((route) => route.backend === selected.backend.name)}
              models={selected.models}
              aggregate={selected.aggregate}
              statsState={statsState}
              grokUsage={selected.backend.name === 'grok' ? grokUsage.data : undefined}
              minimaxUsageQuery={
                selected.backend.name === 'minimax-code' && minimaxEnabled ? minimaxUsage : undefined
              }
              openDesignUsageQuery={
                selected.backend.name === 'opendesign' && openDesignEnabled ? openDesignUsage : undefined
              }
              zaiUsageQuery={selected.backend.name === 'zai' && zaiEnabled ? zaiUsage : undefined}
              minimaxTokenPlanUsageQuery={
                selected.backend.name === 'minimax-token-plan' && minimaxTokenPlanEnabled ? minimaxTokenPlanUsage : undefined
              }
              series={history.data?.series}
              seriesLoading={history.isPending}
              seriesError={history.error?.message}
              range={historyRange}
              onRangeChange={setHistoryRange}
            />
          </Suspense>
        )}
      </Drawer>
    </Fade>
  )
}
