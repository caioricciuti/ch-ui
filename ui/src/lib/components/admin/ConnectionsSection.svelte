<script lang="ts">
  import { onMount, untrack } from 'svelte'
  import { apiGet, apiPost, apiPut, apiDel } from '../../api/client'
  import { formatDate, formatRelativeTime } from '../../utils/format'
  import { takePageIntent, takeBackgroundWorker, takeSSOConnection } from '../../stores/page-intent.svelte'
  import { getSession } from '../../stores/session.svelte'
  import { success as toastSuccess, error as toastError, errorFrom as toastErrorFrom, warning as toastWarning } from '../../stores/toast.svelte'
  import Button from '../common/Button.svelte'
  import Input from '../common/Input.svelte'
  import Badge from '../common/Badge.svelte'
  import Sheet from '../common/Sheet.svelte'
  import Tabs from '../common/Tabs.svelte'
  import FormField from '../common/FormField.svelte'
  import ConfirmDialog from '../common/ConfirmDialog.svelte'
  import Spinner from '../common/Spinner.svelte'
  import BackgroundAccountsSheet from './BackgroundAccountsSheet.svelte'
  import SSOIdentitySheet from './SSOIdentitySheet.svelte'
  import DataTable, { type DataColumn } from '../common/DataTable.svelte'
  import { Plus, RefreshCw, Copy, KeyRound, Pencil, Trash2, Search, AlertTriangle } from '@lucide/svelte'

  // Every ClickHouse this instance can reach: direct URLs the server dials,
  // and remote agents that dial in with a token. Self-contained: loads on
  // mount, owns its create and edit sheets, token reveal and delete confirm.
  type TunnelConnection = {
    id: string
    name: string
    type?: 'direct' | 'tunnel'
    clickhouse_url?: string
    is_embedded?: boolean
    status: string
    online: boolean
    created_at: string
    last_seen?: string
    host_info?: { hostname?: string; os?: string } | null
    /** Agent connections: the ClickHouse server the agent last reported. Absent for agents too old to report it. */
    agent_endpoint?: string
    /** When the connection last moved to a different ClickHouse server and the old server's state was cleared. */
    server_reset_at?: string
    /** Present only while SSO sign-in is on: whether the connection has its SSO account. */
    sso_set?: boolean
    /** Set only on the update that pointed the connection at a different ClickHouse server. */
    reset?: ConnectionReset
  }
  type ConnectionReset = {
    sessions: number
    role_overrides: number
    sso_users: number
    sso_account: boolean
    background_accounts: number
    mcp_keys: number
    dashboard_shares: number
  }
  type TunnelTokenResponse = {
    tunnel_token: string
    setup_instructions?: { connect?: string; service?: string }
    message?: string
    connection?: { id?: string; name?: string }
  }
  type TokenPreview = {
    connectionId: string
    connectionName: string
    token: string
    connectCmd: string
    serviceCmd: string
  }
  type Row = Record<string, unknown>

  let tunnels = $state<TunnelConnection[]>([])
  let tunnelsLoading = $state(false)
  let search = $state('')

  let createOpen = $state(false)
  let createMode = $state<'direct' | 'tunnel'>('direct')
  let createName = $state('')
  let createUrl = $state('')
  let createLoading = $state(false)

  // Token reveal lives in its own sheet: shown right after creating an agent
  // connection, and again from the row actions (view / regenerate).
  let tokenPreview = $state<TokenPreview | null>(null)
  let tokenOpen = $state(false)

  // Edit: rename any non-embedded connection; direct ones can also change URL.
  let editTarget = $state<TunnelConnection | null>(null)
  let editName = $state('')
  let editUrl = $state('')
  let editLoading = $state(false)
  const editIsDirect = $derived(editTarget?.type === 'direct')
  const editNameChanged = $derived(editTarget !== null && editName.trim() !== editTarget.name)
  const editUrlChanged = $derived(editIsDirect && editUrl.trim() !== (editTarget?.clickhouse_url ?? ''))

  let deleteTarget = $state<TunnelConnection | null>(null)
  let deleteLoading = $state(false)
  let backgroundTarget = $state<TunnelConnection | null>(null)
  let backgroundWorker = $state<string | undefined>(undefined)
  let ssoTarget = $state<TunnelConnection | null>(null)

  // "Background accounts" deep links from Performance, Reports and alerts
  // land here: open the sheet for the session's connection once the list
  // has loaded (or at once when it already has).
  let backgroundPending = false
  // The switcher's "Set up SSO" lands here with a connection id.
  let ssoPending: string | null = null

  onMount(() => {
    void loadTunnels()
  })

  $effect(() => {
    if (!takePageIntent('background-accounts')) return
    untrack(() => {
      backgroundPending = true
      backgroundWorker = takeBackgroundWorker() ?? undefined
      if (tunnels.length) openPendingBackground()
    })
  })

  $effect(() => {
    if (!takePageIntent('sso-setup')) return
    untrack(() => {
      ssoPending = takeSSOConnection()
      if (tunnels.length) openPendingSSO()
    })
  })

  function openPendingSSO() {
    if (!ssoPending) return
    const conn = tunnels.find((c) => c.id === ssoPending)
    ssoPending = null
    if (conn) ssoTarget = conn
  }

  // Connections to copy an SSO setup from: those that have one.
  const ssoSources = $derived(tunnels.filter((c) => c.sso_set === true).map((c) => ({ id: c.id, name: c.name })))
  const ssoOn = $derived(tunnels.some((c) => c.sso_set !== undefined))

  function openPendingBackground() {
    if (!backgroundPending) return
    backgroundPending = false
    const id = getSession()?.connectionId
    const conn = tunnels.find((c) => c.id === id) ?? (tunnels.length === 1 ? tunnels[0] : undefined)
    if (conn) backgroundTarget = conn
  }

  async function loadTunnels() {
    tunnelsLoading = true
    try {
      tunnels = await apiGet<TunnelConnection[]>('/api/connections')
    } catch (e) {
      toastErrorFrom(e)
    } finally {
      tunnelsLoading = false
      openPendingBackground()
      openPendingSSO()
    }
  }

  function setTokenPreview(connection: { id: string; name: string }, payload: TunnelTokenResponse) {
    tokenPreview = {
      connectionId: connection.id,
      connectionName: connection.name,
      token: payload.tunnel_token ?? '',
      connectCmd: payload.setup_instructions?.connect ?? '',
      serviceCmd: payload.setup_instructions?.service ?? '',
    }
    tokenOpen = true
  }

  function openCreate() {
    createName = ''
    createUrl = ''
    createMode = 'direct'
    createOpen = true
  }

  async function createTunnel() {
    const name = createName.trim()
    if (!name) {
      toastError('Connection name is required')
      return
    }
    const url = createUrl.trim()
    if (createMode === 'direct' && !url) {
      toastError('ClickHouse URL is required for a direct connection')
      return
    }
    createLoading = true
    try {
      const body = createMode === 'direct' ? { name, type: 'direct', clickhouse_url: url } : { name }
      const res = await apiPost<TunnelTokenResponse>('/api/connections', body)
      const ssoHint = ssoOn ? ' Set up SSO from its row so people who sign in through SSO can use it.' : ''
      toastSuccess((createMode === 'direct' ? `Connection "${name}" created and connecting to ${url}.` : `Agent connection "${name}" created.`) + ssoHint)
      createOpen = false
      await loadTunnels()
      const created = res.connection
      if (created?.id && created?.name && res.tunnel_token) {
        setTokenPreview({ id: created.id, name: created.name }, res)
      }
    } catch (e) {
      toastErrorFrom(e)
    } finally {
      createLoading = false
    }
  }

  function openEdit(conn: TunnelConnection) {
    editTarget = conn
    editName = conn.name
    editUrl = conn.clickhouse_url ?? ''
  }

  function closeEdit() {
    if (editLoading) return
    editTarget = null
  }

  async function saveEdit() {
    if (!editTarget) return
    const target = editTarget
    const name = editName.trim()
    const url = editUrl.trim()
    if (!name) {
      toastError('Connection name cannot be empty')
      return
    }
    if (editIsDirect && !url) {
      toastError('ClickHouse URL is required for a direct connection')
      return
    }
    const body: { name?: string; clickhouse_url?: string } = {}
    if (editNameChanged) body.name = name
    if (editUrlChanged) body.clickhouse_url = url
    if (body.name === undefined && body.clickhouse_url === undefined) {
      editTarget = null
      return
    }
    editLoading = true
    try {
      const res = await apiPut<TunnelConnection>(`/api/connections/${encodeURIComponent(target.id)}`, body)
      if (res?.reset) {
        toastWarning(`Connection "${name}" now points at a different ClickHouse server. Cleared from the old one: ${resetSummary(res.reset)}.`, { duration: 15000 })
      } else {
        toastSuccess(body.clickhouse_url !== undefined ? `Connection "${name}" updated and reconnecting` : `Connection "${name}" updated`)
      }
      editTarget = null
      await loadTunnels()
    } catch (e) {
      toastErrorFrom(e)
    } finally {
      editLoading = false
    }
  }

  async function confirmDelete() {
    if (!deleteTarget) return
    const target = deleteTarget
    deleteLoading = true
    try {
      await apiDel(`/api/connections/${encodeURIComponent(target.id)}`)
      toastSuccess(`Connection "${target.name}" deleted`)
      if (tokenPreview?.connectionId === target.id) {
        tokenPreview = null
        tokenOpen = false
      }
      deleteTarget = null
      await loadTunnels()
    } catch (e) {
      toastErrorFrom(e)
    } finally {
      deleteLoading = false
    }
  }

  async function viewToken(conn: TunnelConnection) {
    try {
      const res = await apiGet<TunnelTokenResponse>(`/api/connections/${encodeURIComponent(conn.id)}/token`)
      setTokenPreview(conn, res)
    } catch (e) {
      toastErrorFrom(e)
    }
  }

  async function regenerateToken(conn: TunnelConnection) {
    try {
      const res = await apiPost<TunnelTokenResponse>(`/api/connections/${encodeURIComponent(conn.id)}/regenerate-token`)
      setTokenPreview(conn, res)
      toastSuccess(res.message || `Token regenerated for "${conn.name}"`)
    } catch (e) {
      toastErrorFrom(e)
    }
  }

  async function copyText(value: string, label: string) {
    if (!value) {
      toastError(`${label} is empty`)
      return
    }
    try {
      await navigator.clipboard.writeText(value)
      toastSuccess(`${label} copied`)
    } catch {
      toastError('Clipboard unavailable')
    }
  }

  function typeLabel(conn: TunnelConnection): string {
    if (conn.is_embedded) return 'Embedded'
    return conn.type === 'direct' ? 'Direct' : 'Agent'
  }

  function target(conn: TunnelConnection): string {
    return conn.clickhouse_url || conn.agent_endpoint || conn.host_info?.hostname || '—'
  }

  function resetSummary(r: ConnectionReset): string {
    const parts = [
      [r.sessions, 'session(s) signed out'],
      [r.role_overrides, 'role override(s)'],
      [r.sso_users, 'per-person SSO user(s)'],
      [r.background_accounts, 'background account(s) disabled'],
      [r.mcp_keys, 'MCP key(s) revoked'],
      [r.dashboard_shares, 'share link(s)'],
    ]
      .filter(([n]) => (n as number) > 0)
      .map(([n, label]) => `${n} ${label}`)
    if (r.sso_account) parts.push('SSO account')
    return parts.length ? parts.join(', ') : 'nothing was stored'
  }

  // A reset in the last week is worth flagging in the list.
  function recentReset(conn: TunnelConnection): boolean {
    if (!conn.server_reset_at) return false
    const at = Date.parse(conn.server_reset_at)
    return Number.isFinite(at) && Date.now() - at < 7 * 86400000
  }

  // An online agent that has never reported its server is older than the check.
  function agentTooOld(conn: TunnelConnection): boolean {
    return conn.type !== 'direct' && !conn.is_embedded && conn.online && !conn.agent_endpoint
  }

  const rows = $derived.by<Row[]>(() => {
    const term = search.trim().toLowerCase()
    return tunnels
      .filter((c) => {
        if (!term) return true
        return (
          c.name.toLowerCase().includes(term) ||
          (c.clickhouse_url ?? '').toLowerCase().includes(term) ||
          (c.host_info?.hostname ?? '').toLowerCase().includes(term) ||
          (c.agent_endpoint ?? '').toLowerCase().includes(term) ||
          typeLabel(c).toLowerCase().includes(term)
        )
      })
      .map((c) => ({ ...c, type_label: typeLabel(c), target_label: target(c), online_label: c.online ? 'Online' : 'Offline' }))
  })

  const columns: DataColumn<Row>[] = [
    { key: 'online_label', label: 'Status', width: '110px' },
    { key: 'name', label: 'Name' },
    { key: 'type_label', label: 'Type', width: '110px' },
    { key: 'target_label', label: 'Target', mono: true, truncate: true, width: '32%' },
    { key: 'last_seen', label: 'Last seen', width: '130px', format: (v) => (v ? formatRelativeTime(v) : '—') },
    { key: 'created_at', label: 'Created', width: '160px', format: (v) => formatDate(v) },
  ]

  function asConn(row: Row): TunnelConnection {
    return row as unknown as TunnelConnection
  }
</script>

<div class="flex h-full min-h-0 flex-col">
  <div class="flex h-10 shrink-0 items-center gap-2 px-5">
    <div class="relative">
      <Search size={13} class="pointer-events-none absolute left-2.5 top-1/2 -translate-y-1/2 text-fg-4" />
      <Input size="sm" type="search" class="w-64 pl-8" placeholder="Search connections" bind:value={search} spellcheck={false} />
    </div>
    <Button icon variant="ghost" size="sm" aria-label="Refresh connections" title="Refresh" onclick={() => void loadTunnels()}>
      <RefreshCw size={14} />
    </Button>
    <span class="ml-auto text-xs text-fg-4">{rows.length} connection{rows.length === 1 ? '' : 's'}</span>
    <Button size="sm" onclick={openCreate}>
      <Plus size={14} /> Add connection
    </Button>
  </div>

  <div class="min-h-0 flex-1 px-5 pb-4">
    {#if tunnelsLoading && tunnels.length === 0}
      <div class="flex h-full items-center justify-center"><Spinner /></div>
    {:else}
      <div class="h-full overflow-hidden rounded-lg border border-edge-subtle bg-surface">
        <DataTable
          fill
          actionsVisible
          {columns}
          {rows}
          rowKey={(r) => String(r.id)}
          sort={{ key: 'name', dir: 'asc' }}
          emptyTitle={search ? 'Nothing matches' : 'No connections yet'}
          emptyDescription={search ? 'Try another search.' : 'Add a direct URL, or create a remote agent that dials in from behind a firewall.'}
        >
          {#snippet cell(row, col, value)}
            {#if col.key === 'online_label'}
              <Badge dot tone={row.online ? 'success' : 'neutral'}>{value}</Badge>
            {:else if col.key === 'name'}
              <span class="flex min-w-0 items-center gap-1.5">
                <span class="truncate font-medium text-fg">{value}</span>
                {#if row.sso_set === false}
                  <Badge tone="warning" title="People who sign in through SSO cannot use this connection until it has an SSO account">SSO not set up</Badge>
                {/if}
                {#if recentReset(asConn(row))}
                  <Badge
                    tone="warning"
                    title={`Moved to a different ClickHouse server ${formatRelativeTime(String(row.server_reset_at))}. Sessions, role overrides, per-person SSO users, the SSO account, background service accounts, MCP keys and share links of the old server were cleared. Details are in the audit log.`}
                  >Server changed</Badge>
                {/if}
              </span>
            {:else if col.key === 'type_label'}
              <Badge tone={value === 'Embedded' ? 'brand' : 'neutral'}>{value}</Badge>
            {:else if col.key === 'target_label' && agentTooOld(asConn(row))}
              <span class="flex min-w-0 items-center gap-1.5">
                <span class="truncate">{value}</span>
                <Badge
                  tone="neutral"
                  title="This agent is too old to report which ClickHouse server it reaches, so CH-UI cannot clear the old server's credentials if it is re-pointed. Update the agent."
                >Update agent</Badge>
              </span>
            {:else}
              {value}
            {/if}
          {/snippet}
          {#snippet actions(row)}
            {@const conn = asConn(row)}
            <Button variant="ghost" size="xs" onclick={() => { backgroundWorker = undefined; backgroundTarget = conn }}>Background accounts</Button>
            <Button variant="ghost" size="xs" title="How SSO people reach ClickHouse on this connection" onclick={() => (ssoTarget = conn)}>SSO</Button>
            {#if conn.type !== 'direct' && !conn.is_embedded}
              <Button icon variant="ghost" size="xs" aria-label="Show agent token" title="Show token" onclick={() => void viewToken(conn)}>
                <KeyRound size={13} />
              </Button>
              <Button icon variant="ghost" size="xs" aria-label="Regenerate agent token" title="Regenerate token" onclick={() => void regenerateToken(conn)}>
                <RefreshCw size={13} />
              </Button>
            {/if}
            {#if conn.is_embedded}
              <span class="px-1 text-[11px] text-fg-4" title="Set by server config (clickhouse_url / connection_name)">Server config</span>
            {:else}
              <Button icon variant="ghost" size="xs" aria-label="Edit connection" title="Edit" onclick={() => openEdit(conn)}>
                <Pencil size={13} />
              </Button>
              <Button icon variant="ghost" size="xs" aria-label="Delete connection" title="Delete" onclick={() => (deleteTarget = conn)}>
                <Trash2 size={13} />
              </Button>
            {/if}
          {/snippet}
        </DataTable>
      </div>
    {/if}
  </div>
</div>

{#if backgroundTarget}
  <BackgroundAccountsSheet connection={backgroundTarget} worker={backgroundWorker} onclose={() => (backgroundTarget = null)} />
{/if}

{#if ssoTarget}
  <SSOIdentitySheet
    connection={ssoTarget}
    copySources={ssoSources.filter((s) => s.id !== ssoTarget?.id)}
    onclose={() => { ssoTarget = null; void loadTunnels() }}
  />
{/if}

<Sheet
  open={createOpen}
  title="Add connection"
  description="Direct connections talk to ClickHouse over HTTP from this server. Remote agents run next to a ClickHouse behind a firewall and dial in."
  size="lg"
  onclose={() => (createOpen = false)}
>
  <form
    class="space-y-4"
    onsubmit={(e) => {
      e.preventDefault()
      void createTunnel()
    }}
  >
    <Tabs
      variant="segmented"
      items={[{ id: 'direct', label: 'Direct URL' }, { id: 'tunnel', label: 'Remote agent' }]}
      value={createMode}
      onchange={(id) => (createMode = id as typeof createMode)}
    />
    <p class="text-[13px] leading-relaxed text-fg-3">
      {createMode === 'direct'
        ? 'Connect to a ClickHouse server this CH-UI instance can reach over HTTP(S). No agent needed; it connects immediately.'
        : 'For ClickHouse servers behind a firewall: CH-UI issues a token, then you run the ch-ui agent next to that server.'}
    </p>
    <FormField label="Connection name" for="conn-name" required controlWidth="lg">
      <Input id="conn-name" placeholder="warehouse-prod" bind:value={createName} required />
    </FormField>
    {#if createMode === 'direct'}
      <FormField label="ClickHouse URL" for="conn-url" required controlWidth="lg" hint="HTTP interface, usually port 8123.">
        <Input id="conn-url" mono placeholder="http://clickhouse-host:8123" bind:value={createUrl} required />
      </FormField>
    {/if}
  </form>
  {#snippet footer()}
    <Button variant="ghost" size="sm" onclick={() => (createOpen = false)}>Cancel</Button>
    <Button
      size="sm"
      loading={createLoading}
      disabled={!createName.trim() || (createMode === 'direct' && !createUrl.trim())}
      onclick={() => void createTunnel()}
    >
      {createMode === 'direct' ? 'Add connection' : 'Create agent token'}
    </Button>
  {/snippet}
</Sheet>

<Sheet
  open={editTarget !== null}
  title="Edit connection"
  description={editIsDirect
    ? 'Rename the connection or point it at another ClickHouse URL. Saving a new URL restarts this connection\'s connector. A URL on a different server signs everyone out and clears what belonged to the old server: role overrides, per-person SSO users, the SSO account, background service accounts, MCP keys and share links.'
    : 'Rename the connection. The agent and its token are not affected. If the agent is re-pointed at a different ClickHouse server, CH-UI clears what belonged to the old one when it next connects.'}
  size="lg"
  onclose={closeEdit}
>
  <form
    class="space-y-4"
    onsubmit={(e) => {
      e.preventDefault()
      void saveEdit()
    }}
  >
    <FormField label="Connection name" for="conn-edit-name" required controlWidth="lg">
      <Input id="conn-edit-name" bind:value={editName} required />
    </FormField>
    {#if editIsDirect}
      <FormField label="ClickHouse URL" for="conn-edit-url" required controlWidth="lg" hint="HTTP interface, usually port 8123.">
        <Input id="conn-edit-url" mono placeholder="http://clickhouse-host:8123" bind:value={editUrl} required spellcheck={false} />
      </FormField>
    {/if}
    <button type="submit" class="sr-only" aria-hidden="true" tabindex="-1"></button>
  </form>
  {#snippet footer()}
    <Button variant="ghost" size="sm" onclick={closeEdit}>Cancel</Button>
    <Button
      size="sm"
      loading={editLoading}
      disabled={!editName.trim() || (editIsDirect && !editUrl.trim()) || (!editNameChanged && !editUrlChanged)}
      onclick={() => void saveEdit()}
    >
      Save changes
    </Button>
  {/snippet}
</Sheet>

<Sheet
  open={tokenOpen && !!tokenPreview}
  title={tokenPreview ? `Agent token for ${tokenPreview.connectionName}` : 'Agent token'}
  description="Run the ch-ui agent next to the ClickHouse server with this token."
  size="lg"
  onclose={() => (tokenOpen = false)}
>
  {#if tokenPreview}
    <div class="space-y-4">
      <div class="flex items-start gap-2 rounded-md bg-warning-soft px-3 py-2 text-[13px] text-fg">
        <AlertTriangle size={14} class="mt-0.5 shrink-0 text-warning" />
        <span>Copy the token now. Regenerating it invalidates the one the agent is using.</span>
      </div>
      <div>
        <div class="mb-1 flex items-center justify-between">
          <span class="text-xs font-medium text-fg-2">Token</span>
          <Button size="xs" variant="outline" onclick={() => copyText(tokenPreview?.token ?? '', 'Token')}>
            <Copy size={12} /> Copy
          </Button>
        </div>
        <pre class="overflow-x-auto rounded-md border border-edge-subtle bg-surface-2 p-2.5 font-mono text-[11px] text-fg">{tokenPreview.token}</pre>
      </div>
      {#if tokenPreview.connectCmd}
        <div>
          <div class="mb-1 flex items-center justify-between">
            <span class="text-xs font-medium text-fg-2">Connect command</span>
            <Button size="xs" variant="outline" onclick={() => copyText(tokenPreview?.connectCmd ?? '', 'Connect command')}>
              <Copy size={12} /> Copy
            </Button>
          </div>
          <pre class="overflow-x-auto rounded-md border border-edge-subtle bg-surface-2 p-2.5 font-mono text-[11px] text-fg">{tokenPreview.connectCmd}</pre>
        </div>
      {/if}
      {#if tokenPreview.serviceCmd}
        <div>
          <div class="mb-1 flex items-center justify-between">
            <span class="text-xs font-medium text-fg-2">Run as a service</span>
            <Button size="xs" variant="outline" onclick={() => copyText(tokenPreview?.serviceCmd ?? '', 'Service command')}>
              <Copy size={12} /> Copy
            </Button>
          </div>
          <pre class="overflow-x-auto rounded-md border border-edge-subtle bg-surface-2 p-2.5 font-mono text-[11px] text-fg">{tokenPreview.serviceCmd}</pre>
        </div>
      {/if}
    </div>
  {/if}
  {#snippet footer()}
    <Button size="sm" onclick={() => (tokenOpen = false)}>Done</Button>
  {/snippet}
</Sheet>

<ConfirmDialog
  open={deleteTarget !== null}
  title="Delete connection?"
  description={deleteTarget ? `Delete "${deleteTarget.name}"? Any agent using it is disconnected. This cannot be undone.` : ''}
  confirmLabel="Delete"
  destructive={true}
  loading={deleteLoading}
  onconfirm={confirmDelete}
  oncancel={() => (deleteTarget = null)}
/>
