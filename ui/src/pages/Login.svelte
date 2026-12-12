<script lang="ts">
  import { onDestroy, onMount } from "svelte";
  import { listConnections, getAuthConfig, submitSetup, type AuthConfig } from "../lib/api/auth";
  import { ApiError } from "../lib/api/client";
  import { login, getError } from "../lib/stores/session.svelte";
  import { success as toastSuccess, error as toastError } from "../lib/stores/toast.svelte";
  import type { Connection } from "../lib/types/api";
  import Combobox from "../lib/components/common/Combobox.svelte";
  import Spinner from "../lib/components/common/Spinner.svelte";
  import Sheet from "../lib/components/common/Sheet.svelte";
  import FormField from "../lib/components/common/FormField.svelte";
  import Input from "../lib/components/common/Input.svelte";
  import Button from "../lib/components/common/Button.svelte";
  import {
    Wifi,
    WifiOff,
    Database,
    ShieldCheck,
    ArrowRight,
    AlertTriangle,
    BookOpen,
    ExternalLink,
    Plug,
  } from "@lucide/svelte";
  import logo from "../assets/logo.png";

  let connections = $state<Connection[]>([]);
  let loadingConnections = $state(true);
  let selectedId = $state("");
  let username = $state("");
  let password = $state("");
  let submitting = $state(false);
  let localError = $state<string | null>(null);
  let showSetupSheet = $state(false);
  let setupClickHouseURL = $state("http://localhost:8123");
  let setupConnectionName = $state("Local ClickHouse");

  // First-run setup: a one-time code from the server log creates a direct connection.
  let setupOpen = $state(false);
  let showSetupForm = $state(false);
  let setupCode = $state("");
  let setupFormName = $state("ClickHouse");
  let setupFormURL = $state("");
  let setupSaving = $state(false);
  let destroyed = false;

  // Sign-in with a typed ClickHouse URL, only when the server allows it.
  // Chosen as the last Connection option; the server saves it as a connection.
  const URL_OPTION = "__clickhouse_url__";
  let loginUrlAllowed = $state(false);
  let loginURL = $state("");

  let ssoEnabled = $state(false);
  // SSO only: password sign-in is off, so the page shows only the SSO button.
  let ssoOnly = $state(false);
  let ssoLoginUrl = $state("/api/auth/oidc/login");
  let ssoError = $state<string | null>(null);

  type LoginErrorKind = "auth" | "connection" | "rateLimit" | "generic";

  /**
   * "direct": CH-UI connects to ClickHouse itself (embedded or direct
   * connection). "agent": a ch-ui connect agent does. The server sends it on
   * /api/auth/connections; older servers do not, so it can be missing.
   */
  type ConnectionKind = "direct" | "agent";

  function connectionKind(c: Connection | null): ConnectionKind | null {
    if (!c) return null;
    const kind: unknown = (c as Connection & { kind?: unknown }).kind;
    return kind === "direct" || kind === "agent" ? kind : null;
  }

  type LoginHelp = {
    title: string;
    detail?: string;
  };

  function classifyLoginError(message: string | null): LoginErrorKind | null {
    if (!message) return null;
    const normalized = message.toLowerCase();
    if (normalized.includes("invalid credentials") || normalized.includes("authentication failed")) {
      return "auth";
    }
    if (normalized.includes("connection offline") || normalized.includes("is offline") || normalized.includes("connection to clickhouse failed") || normalized.includes("could not reach") || normalized.includes("unreachable") || normalized.includes("tunnel")) {
      return "connection";
    }
    if (normalized.includes("too many login attempts") || normalized.includes("retry in")) {
      return "rateLimit";
    }
    return "generic";
  }

  function buildLoginHelp(kind: LoginErrorKind | null, conn: ConnectionKind | null, message: string): LoginHelp | null {
    if (!kind) return null;
    if (kind === "auth") {
      return {
        title: "Authentication failed",
        detail: "Check the username and password, and that the right connection is selected.",
      };
    }
    if (kind === "connection") {
      // The server message already names the URL and the likely cause.
      const explained = message.toLowerCase().includes("could not reach");
      if (conn === "direct" || urlMode) {
        return {
          title: "Can't reach ClickHouse",
          detail: explained
            ? undefined
            : "CH-UI connects to ClickHouse itself for this connection. Check the URL uses the HTTP port (8123, or 8443 for HTTPS), not the native port 9000, and that ClickHouse is running. Inside Docker, localhost is the container; use host.docker.internal.",
        };
      }
      if (conn === "agent") {
        return {
          title: "Connection unavailable",
          detail: explained
            ? "The agent is running but could not reach ClickHouse from its machine."
            : "This connection goes through a ch-ui connect agent. Start the agent on a machine that can reach ClickHouse, then retry.",
        };
      }
      return {
        title: "Connection unavailable",
        detail: explained ? undefined : "CH-UI could not reach ClickHouse for this connection. Check that ClickHouse (or its agent) is running, then retry.",
      };
    }
    if (kind === "rateLimit") {
      return {
        title: "Login temporarily blocked",
        detail: "Wait for the retry window and try again.",
      };
    }
    return { title: "Login failed" };
  }

  function errorMessage(e: unknown, fallback: string): string {
    return e instanceof Error && e.message ? e.message : fallback;
  }

  function applyAuthConfig(cfg: AuthConfig) {
    ssoEnabled = cfg.oidc_enabled;
    ssoOnly = cfg.oidc_enabled && cfg.sso_only === true;
    if (cfg.oidc_login_url) ssoLoginUrl = cfg.oidc_login_url;
    setupOpen = cfg.setup_open === true;
    loginUrlAllowed = cfg.login_url_allowed === true;
  }

  onDestroy(() => {
    destroyed = true;
  });

  onMount(async () => {
    try {
      const params = new URLSearchParams(window.location.search);
      const err = params.get("sso_error");
      if (err) ssoError = err;
    } catch {}

    const config = getAuthConfig().then(applyAuthConfig);

    try {
      connections = await listConnections();
      if (connections.length === 1) {
        selectedId = connections[0].id;
      }
    } catch (e) {
      localError = errorMessage(e, "Failed to load connections");
    }
    // Wait for the config so zero connections can open in URL mode
    // instead of flashing the "No connections configured" state.
    await config;
    if (loginUrlAllowed && connections.length === 0) {
      selectedId = URL_OPTION;
    }
    loadingConnections = false;
  });

  async function handleSubmit(e: SubmitEvent) {
    e.preventDefault();
    if (urlMode) {
      await submitWithURL();
      return;
    }
    if (!selectedId || !username) {
      localError = "Connection and username are required";
      return;
    }
    const selected = connections.find((c) => c.id === selectedId);
    if (selected && !selected.online) {
      localError = `Connection "${selected.name}" is offline. Bring it online and retry.`;
      return;
    }

    localError = null;
    submitting = true;
    try {
      await login(selectedId, username, password);
    } catch (e) {
      localError = errorMessage(e, "Login failed");
    } finally {
      submitting = false;
    }
  }

  async function submitWithURL() {
    const url = loginURL.trim();
    if (!url || !username) {
      localError = "ClickHouse URL and username are required";
      return;
    }
    localError = null;
    submitting = true;
    try {
      await login("", username, password, url);
    } catch (e) {
      localError = errorMessage(e, "Login failed");
      // The server may have saved the connection before the login failed.
      // Reload the list but stay in URL mode with the typed URL.
      try {
        connections = await listConnections();
      } catch {}
      selectedId = URL_OPTION;
    } finally {
      submitting = false;
    }
  }

  function openSetupForm() {
    setupCode = "";
    showSetupForm = true;
  }

  const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

  // The connector for a new connection starts in the background, so it can
  // report offline for a moment. Re-list a few times until it comes online.
  async function reloadConnectionsUntilOnline(id: string) {
    for (let attempt = 0; attempt < 10 && !destroyed; attempt++) {
      try {
        connections = await listConnections();
      } catch (e) {
        localError = errorMessage(e, "Failed to load connections");
        return;
      }
      if (connections.find((c) => c.id === id)?.online) return;
      await sleep(1000);
    }
  }

  async function handleSetupSubmit(e: SubmitEvent) {
    e.preventDefault();
    const code = setupCode.trim();
    const name = setupFormName.trim();
    const url = setupFormURL.trim();
    if (!code || !name || !url || setupSaving) return;

    setupSaving = true;
    try {
      const res = await submitSetup(code, name, url);
      showSetupForm = false;
      setupCode = "";
      localError = null;
      // Select before reloading so the login request sends this connection,
      // not the server default (connections[0]).
      selectedId = res.connection.id;
      toastSuccess(`Connection "${res.connection.name}" saved`);
      await reloadConnectionsUntilOnline(res.connection.id);
    } catch (err) {
      toastError(errorMessage(err, "Setup failed"));
      // 401 can burn the code, 404 means closed, 410 expired: re-read whether setup is still open.
      if (err instanceof ApiError && (err.status === 401 || err.status === 404 || err.status === 410)) {
        applyAuthConfig(await getAuthConfig());
        if (!setupOpen) showSetupForm = false;
      }
    } finally {
      setupSaving = false;
    }
  }

  function shellQuote(value: string): string {
    return `'${value.replace(/'/g, `'\"'\"'`)}'`;
  }

  const error = $derived(localError || getError());
  const urlMode = $derived(loginUrlAllowed && selectedId === URL_OPTION);
  const selectedConnection = $derived(connections.find((c) => c.id === selectedId) || null);
  const canSubmit = $derived(
    urlMode
      ? Boolean(loginURL.trim() && username)
      : Boolean(selectedId && username && (selectedConnection ? selectedConnection.online : false))
  );
  const connectionOptions = $derived([
    ...connections.map((conn) => ({
      value: conn.id,
      label: conn.name,
      hint: conn.online ? "Online" : "Offline",
      keywords: `${conn.name} ${conn.id}`,
    })),
    ...(loginUrlAllowed
      ? [{ value: URL_OPTION, label: "Other ClickHouse URL", hint: "Type a URL to connect to", keywords: "url other new" }]
      : []),
  ]);
  const errorKind = $derived(classifyLoginError(error));
  const loginHelp = $derived(buildLoginHelp(errorKind, connectionKind(selectedConnection), error ?? ""));
  const selectedKind = $derived(connectionKind(selectedConnection));
  // Where the one-time setup code is printed, per way of running CH-UI.
  const setupCodeCommands = [
    ["Docker", "docker logs <container> 2>&1 | grep setup_code"],
    ["systemd", "journalctl -u ch-ui-server | grep setup_code"],
    ["Helm", "kubectl logs deploy/<release>-ch-ui | grep setup_code"],
    ["Detached", "grep setup_code ./ch-ui-server.log"],
  ] as const;
  const showSetupRecoveryCTA = $derived(errorKind === "connection" || errorKind === "rateLimit");
  const canSubmitSetup = $derived(Boolean(setupCode.trim() && setupFormName.trim() && setupFormURL.trim()));
  const quickHelpURL = "https://github.com/caioricciuti/ch-ui#cant-log-in";
  const cantLoginDocsURL = "https://ch-ui.com/docs/cant-login/";
  const dockerDocsURL = "https://github.com/caioricciuti/ch-ui#quick-start-docker";
  const normalizedSetupURL = $derived(setupClickHouseURL.trim() || "http://localhost:8123");
  const normalizedSetupConnectionName = $derived(setupConnectionName.trim() || "Local ClickHouse");
  const localCommand = $derived(
    `ch-ui server --clickhouse-url ${shellQuote(normalizedSetupURL)} --connection-name ${shellQuote(normalizedSetupConnectionName)}`
  );
  const localCommandWithBinary = $derived(
    `./ch-ui server --clickhouse-url ${shellQuote(normalizedSetupURL)} --connection-name ${shellQuote(normalizedSetupConnectionName)}`
  );
  const dockerCommand = $derived(
    `docker run --rm -p 3488:3488 -v ch-ui-data:/app/data -e CLICKHOUSE_URL=${shellQuote(normalizedSetupURL)} -e CONNECTION_NAME=${shellQuote(normalizedSetupConnectionName)} ghcr.io/caioricciuti/ch-ui:latest`
  );
</script>

{#snippet ssoSignIn()}
  {#if ssoError}
    <div class="rounded-md bg-danger-soft px-3 py-2 text-[12px] text-danger">{ssoError}</div>
  {/if}
  <button
    type="button"
    class="inline-flex h-10 w-full items-center justify-center gap-2 rounded-md text-[14px] {ssoOnly
      ? 'bg-accent font-semibold text-accent-fg transition-[filter] hover:brightness-110 active:brightness-95'
      : 'border border-edge bg-surface font-medium text-fg transition-colors hover:bg-hover'}"
    onclick={() => (window.location.href = ssoLoginUrl)}
  >
    <ShieldCheck size={15} />
    Sign in with SSO
  </button>
{/snippet}

{#snippet setupCodeHelp()}
  <span class="mt-3 block text-[12px] text-fg-3">
    Find the setup code in the server log:
    <span class="mt-1.5 block space-y-1">
      {#each setupCodeCommands as [where, cmd] (where)}
        <span class="flex items-baseline gap-2">
          <span class="w-14 shrink-0 text-fg-4">{where}</span>
          <code class="min-w-0 break-all rounded bg-surface-2 px-1.5 py-0.5 font-mono text-[11.5px] text-fg-2">{cmd}</code>
        </span>
      {/each}
    </span>
  </span>
{/snippet}

<div class="relative flex h-full w-full overflow-hidden bg-canvas text-fg">
  <!-- Backdrop: 40 px grid on the theme's subtle edge color, plus one soft orange halo behind the form -->
  <div
    class="pointer-events-none absolute inset-0 opacity-[0.35]"
    style="background-image: linear-gradient(var(--edge-subtle) 1px, transparent 1px), linear-gradient(90deg, var(--edge-subtle) 1px, transparent 1px); background-size: 40px 40px;"
  ></div>
  <div class="pointer-events-none absolute left-1/2 top-1/4 h-[520px] w-[520px] -translate-x-1/2 rounded-full bg-accent/12 blur-[140px]"></div>
  <!-- Sign-in form, centered; the page is the form and nothing else. -->
  <main class="relative flex flex-1 flex-col items-center justify-center overflow-y-auto px-6 py-12">
    <div class="w-full max-w-[400px]">
      <div class="mb-8 flex items-center gap-3">
        <img src={logo} alt="CH-UI" class="h-9 w-9 rounded-lg" />
        <span class="text-base font-semibold tracking-tight">CH-UI</span>
      </div>

      <div class="flex items-start justify-between gap-4">
        <div>
          <h1 class="text-[26px] font-semibold tracking-[-0.02em]">Sign in</h1>
          <p class="mt-1 text-[14px] text-fg-3">{ssoOnly ? "Sign in through your identity provider" : "Connect to your ClickHouse instance"}</p>
        </div>
        <button
          type="button"
          class="inline-flex h-8 shrink-0 items-center gap-1.5 rounded-md px-2.5 text-[13px] font-medium text-fg-3 transition-colors hover:bg-hover hover:text-fg"
          onclick={() => (showSetupSheet = true)}
        >
          <BookOpen size={14} />
          Can't login?
        </button>
      </div>

      {#if !ssoOnly}
        <p class="mt-6 inline-flex items-center gap-1.5 text-[12px] text-fg-3">
          <ShieldCheck size={13} class="text-success" />
          Credentials are sent straight to your ClickHouse server.
        </p>
      {/if}

      {#if loadingConnections}
        <div class="mt-10 flex items-center gap-3 text-[13px] text-fg-3">
          <Spinner size="sm" />
          Discovering connections…
        </div>
      {:else if ssoOnly}
        <div class="mt-8 space-y-3">
          {@render ssoSignIn()}
          <p class="text-[12px] text-fg-3">Password sign-in is turned off on this server.</p>
        </div>
      {:else if connections.length === 0 && !loginUrlAllowed}
        <div class="mt-10">
          <div class="flex h-11 w-11 items-center justify-center rounded-md bg-surface-2 text-fg-3">
            <Database size={20} />
          </div>
          <h3 class="mt-4 text-[15px] font-semibold">No connections configured</h3>
          <p class="mt-1 text-[13px] leading-relaxed text-fg-3">
            {#if setupOpen}
              Add the ClickHouse URL with the setup code from the server log, or restart CH-UI with the correct URL.
              {@render setupCodeHelp()}
            {:else}
              No local connection is ready yet. Open setup and restart CH-UI with the correct URL.
            {/if}
          </p>
          <div class="mt-5 flex flex-wrap items-center gap-2">
            {#if setupOpen}
              <button
                type="button"
                class="inline-flex h-9 items-center gap-2 rounded-md bg-accent px-4 text-[13px] font-medium text-accent-fg hover:brightness-110"
                onclick={openSetupForm}
              >
                <Plug size={14} />
                Set up ClickHouse connection
              </button>
            {/if}
            <button
              type="button"
              class={setupOpen
                ? "inline-flex h-9 items-center gap-2 rounded-md px-3 text-[13px] font-medium text-fg-3 hover:bg-hover hover:text-fg"
                : "inline-flex h-9 items-center gap-2 rounded-md bg-accent px-4 text-[13px] font-medium text-accent-fg hover:brightness-110"}
              onclick={() => (showSetupSheet = true)}
            >
              <BookOpen size={14} />
              Open setup guide
            </button>
          </div>
        </div>
      {:else}
        <form onsubmit={handleSubmit} class="mt-8 space-y-5">
          <FormField label="Connection" for="connection" controlWidth="full">
            <Combobox
              id="connection"
              size="lg"
              options={connectionOptions}
              value={selectedId}
              placeholder="Select a connection..."
              onChange={(id) => (selectedId = id)}
            />
            {#if selectedId}
              {@const selected = connections.find((c) => c.id === selectedId)}
              {#if selected}
                <p class="mt-1.5 inline-flex items-center gap-1.5 text-[12px] {selected.online ? 'text-success' : 'text-warning'}">
                  <!-- This is the connector tunnel; ClickHouse itself is only checked when you sign in. -->
                  {#if selected.online}
                    <Wifi size={12} /> {selectedKind === "agent" ? "Agent online" : "Connector online"}
                  {:else}
                    <WifiOff size={12} />
                    {selectedKind === "agent" ? "Agent offline: start ch-ui connect for this connection" : selectedKind === "direct" ? "Built-in connector not running: check the CH-UI server log" : "Connector offline"}
                  {/if}
                </p>
                {#if !selected.online && setupOpen}
                  <button
                    type="button"
                    class="mt-1.5 flex items-center gap-1.5 text-[12px] font-medium text-accent hover:underline"
                    onclick={openSetupForm}
                  >
                    <Plug size={12} />
                    Set up ClickHouse connection
                  </button>
                {/if}
              {/if}
            {/if}
          </FormField>

          {#if urlMode}
            <FormField
              label="ClickHouse URL"
              for="login-clickhouse-url"
              controlWidth="full"
              hint="The server connects to this URL. It is saved as a connection for next time."
            >
              <Input
                id="login-clickhouse-url"
                mono
                bind:value={loginURL}
                placeholder="http://localhost:8123"
                autocomplete="off"
                spellcheck={false}
                class="h-10 px-3 text-[14px]"
              />
            </FormField>
          {/if}

          <FormField label="Username" for="username" controlWidth="full">
            <Input
              id="username"
              bind:value={username}
              placeholder="default"
              autocomplete="username"
              class="h-10 px-3 text-[14px]"
            />
          </FormField>

          <FormField label="Password" for="password" controlWidth="full">
            <Input
              id="password"
              type="password"
              bind:value={password}
              placeholder="Optional"
              autocomplete="current-password"
              class="h-10 px-3 text-[14px]"
            />
          </FormField>

          {#if error}
            <div class="rounded-md border border-danger/30 bg-danger-soft px-3.5 py-3 text-[13px]" role="alert">
              <p class="inline-flex items-center gap-1.5 font-semibold text-danger">
                <AlertTriangle size={14} />
                {loginHelp?.title ?? "Login failed"}
              </p>
              <p class="mt-1 text-fg-2">{error}</p>
              {#if loginHelp?.detail}
                <p class="mt-1 text-fg-3">{loginHelp.detail}</p>
              {/if}
              {#if setupOpen}
                <button
                  type="button"
                  class="mt-3 mr-2 inline-flex h-8 items-center gap-1.5 rounded-md border border-edge bg-surface px-3 text-[12px] font-medium text-fg-2 hover:bg-hover hover:text-fg"
                  onclick={openSetupForm}
                >
                  <Plug size={13} />
                  Set up ClickHouse connection
                </button>
              {/if}
              {#if showSetupRecoveryCTA}
                <button
                  type="button"
                  class="mt-3 inline-flex h-8 items-center gap-1.5 rounded-md border border-edge bg-surface px-3 text-[12px] font-medium text-fg-2 hover:bg-hover hover:text-fg"
                  onclick={() => (showSetupSheet = true)}
                >
                  <BookOpen size={13} />
                  Open setup guide
                </button>
                {#if errorKind === "rateLimit"}
                  <p class="mt-2 text-[12px] text-fg-3">
                    If retries came from the wrong local URL, update setup and restart CH-UI before trying again.
                  </p>
                {/if}
              {/if}
            </div>
          {/if}

          <button
            type="submit"
            class="inline-flex h-10 w-full items-center justify-center gap-2 rounded-md bg-accent text-[14px] font-semibold text-accent-fg transition-[filter] hover:brightness-110 active:brightness-95 disabled:opacity-50 disabled:pointer-events-none"
            disabled={!canSubmit || submitting}
          >
            {#if submitting}
              <Spinner size="sm" />
            {/if}
            Connect
            <ArrowRight size={15} />
          </button>

          {#if ssoEnabled}
            <div class="flex items-center gap-3 text-[12px] text-fg-4">
              <span class="h-px flex-1 bg-edge"></span>
              or
              <span class="h-px flex-1 bg-edge"></span>
            </div>
            {@render ssoSignIn()}
          {/if}
        </form>
      {/if}

      <Sheet
        open={showSetupSheet}
        title="Can't login? Setup guide"
        size="lg"
        onclose={() => (showSetupSheet = false)}
      >
        <div class="space-y-5 text-[13px]">
          {#if ssoOnly}
            <div class="space-y-2 rounded-md border border-edge bg-surface-2 p-4">
              <p class="font-medium text-fg">This server uses SSO only</p>
              <p class="text-fg-2">
                Password sign-in is turned off. Sign in with SSO, or ask a CH-UI admin to check your access in the identity provider.
              </p>
              <p class="text-fg-2">
                If SSO itself is broken, a server operator can set
                <code class="rounded bg-surface px-1 py-0.5 font-mono text-[12px]">CHUI_ALLOW_PASSWORD_LOGIN=true</code>
                and restart CH-UI. Password sign-in then works again until it is unset.
              </p>
            </div>
          {/if}
          {#if loginUrlAllowed || setupOpen}
            <div class="space-y-3 rounded-md border border-edge bg-surface-2 p-4">
              <p class="font-medium text-fg">Fix it from here, no restart</p>
              {#if loginUrlAllowed}
                <div class="flex flex-wrap items-center justify-between gap-3">
                  <p class="text-fg-2">This server lets you sign in with a ClickHouse URL.</p>
                  <Button
                    variant="primary"
                    size="sm"
                    onclick={() => {
                      selectedId = URL_OPTION;
                      showSetupSheet = false;
                    }}
                  >
                    Sign in with a URL
                  </Button>
                </div>
              {/if}
              {#if setupOpen}
                <div class="flex flex-wrap items-center justify-between gap-3">
                  <p class="text-fg-2">Use the setup code from the server log to add a connection.</p>
                  <Button
                    variant={loginUrlAllowed ? "outline" : "primary"}
                    size="sm"
                    onclick={() => {
                      showSetupSheet = false;
                      openSetupForm();
                    }}
                  >
                    Set up ClickHouse connection
                  </Button>
                </div>
              {/if}
            </div>
          {/if}
          <p class="text-fg-2">
            {loginUrlAllowed || setupOpen ? "Or change the server config:" : ""}
            Set the URL and name, run one command, restart CH-UI, then return to sign in.
          </p>
          <div class="grid grid-cols-1 gap-4 sm:grid-cols-2">
            <FormField label="ClickHouse URL" for="sheet-clickhouse-url" controlWidth="full">
              <Input
                id="sheet-clickhouse-url"
                type="url"
                mono
                bind:value={setupClickHouseURL}
                placeholder="http://localhost:8123"
              />
            </FormField>
            <FormField label="Connection name" for="sheet-connection-name" controlWidth="full">
              <Input
                id="sheet-connection-name"
                bind:value={setupConnectionName}
                placeholder="Local ClickHouse"
              />
            </FormField>
          </div>
          <ol class="list-decimal space-y-1.5 pl-5 text-fg-2">
            <li>Stop any running <code class="rounded bg-surface-2 px-1 py-0.5 font-mono text-[12px]">ch-ui server</code> process.</li>
            <li>Run one setup command with your URL and connection name.</li>
            <li>Open <code class="rounded bg-surface-2 px-1 py-0.5 font-mono text-[12px]">http://localhost:3488</code> and sign in with your ClickHouse credentials.</li>
          </ol>

          {#each [
            ['Run with globally installed ch-ui', localCommand],
            ['Run with local binary', localCommandWithBinary],
            ['Run with Docker', dockerCommand],
          ] as [title, cmd]}
            <div>
              <p class="mb-1.5 text-[12px] font-medium text-fg-3">{title}</p>
              <pre class="overflow-x-auto rounded-md bg-surface-2 p-3 font-mono text-[12px] leading-relaxed text-fg">{cmd}</pre>
            </div>
          {/each}

          <div class="flex flex-wrap gap-4">
            <a href={quickHelpURL} target="_blank" rel="noopener" class="inline-flex items-center gap-1 text-accent hover:underline">
              Can't login? Quick path <ExternalLink size={12} />
            </a>
            <a href={cantLoginDocsURL} target="_blank" rel="noopener" class="inline-flex items-center gap-1 text-accent hover:underline">
              Full Can't login doc <ExternalLink size={12} />
            </a>
            <a href={dockerDocsURL} target="_blank" rel="noopener" class="inline-flex items-center gap-1 text-accent hover:underline">
              Docker Quick Start <ExternalLink size={12} />
            </a>
          </div>

          <p class="text-[12px] text-fg-3">
            Setup never stores ClickHouse credentials and commands never include passwords.
          </p>
        </div>
      </Sheet>

      <Sheet
        open={showSetupForm}
        title="Set up ClickHouse connection"
        description="Creates a new connection that CH-UI will use for sign-in. The setup code is printed in the server log at startup and expires after 1 hour or when the first admin signs in."
        onclose={() => (showSetupForm = false)}
      >
        <form id="setup-connection-form" class="space-y-4" onsubmit={handleSetupSubmit}>
          {@render setupCodeHelp()}
          <FormField
            label="Setup code"
            for="setup-code"
            required
            controlWidth="lg"
            hint="Printed in the CH-UI server log at startup"
          >
            <Input
              id="setup-code"
              mono
              bind:value={setupCode}
              placeholder="XXXX-XXXX-XXXX"
              autocomplete="off"
              spellcheck={false}
              required
            />
          </FormField>
          <FormField label="Connection name" for="setup-name" required controlWidth="lg">
            <Input id="setup-name" bind:value={setupFormName} placeholder="ClickHouse" required />
          </FormField>
          <FormField
            label="ClickHouse URL"
            for="setup-url"
            required
            controlWidth="lg"
            hint="HTTP interface as seen from the CH-UI server, usually port 8123."
          >
            <Input
              id="setup-url"
              mono
              bind:value={setupFormURL}
              placeholder="http://clickhouse:8123"
              autocomplete="off"
              spellcheck={false}
              required
            />
          </FormField>
        </form>
        {#snippet footer()}
          <Button variant="ghost" size="sm" onclick={() => (showSetupForm = false)}>Cancel</Button>
          <Button
            type="submit"
            form="setup-connection-form"
            size="sm"
            loading={setupSaving}
            disabled={!canSubmitSetup}
          >
            Save connection
          </Button>
        {/snippet}
      </Sheet>

    </div>
  </main>

  <div class="absolute bottom-6 right-6 z-10 flex items-center gap-5 text-[13px] text-fg-3">
    <a href="https://github.com/caioricciuti/ch-ui" target="_blank" rel="noopener" class="transition-colors hover:text-fg">GitHub</a>
    <a href={cantLoginDocsURL} target="_blank" rel="noopener" class="transition-colors hover:text-fg">Docs</a>
  </div>
</div>
