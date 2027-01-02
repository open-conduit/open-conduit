// @ts-check
import { defineConfig } from 'astro/config';
import starlight from '@astrojs/starlight';

// Published to GitHub Pages at https://open-conduit.github.io/open-conduit/.
export default defineConfig({
	site: 'https://open-conduit.github.io',
	base: '/open-conduit',
	// custom.css takes the web view's fonts and tokens from here, outside the
	// site, which the dev server refuses to serve unless told.
	vite: { server: { fs: { allow: ['.', '../internal/web/static'] } } },
	integrations: [
		starlight({
			title: 'Open Conduit',
			logo: { light: './src/assets/logo-light.svg', dark: './src/assets/logo-dark.svg', alt: '' },
			customCss: ['./src/styles/custom.css'],
			components: { Footer: './src/components/Footer.astro' },
			// Code sits on a sheet like the web view's: no window buttons over
			// a command, and no stripe along the top of a file's tab.
			expressiveCode: {
				defaultProps: { overridesByLang: { 'sh,bash,shell,zsh,console': { frame: 'code' } } },
				styleOverrides: { borderColor: 'var(--rule)', borderRadius: 'var(--radius)' },
				customizeTheme(theme) {
					Object.assign(theme.styleOverrides.frames, {
						editorBackground: 'var(--sheet)',
						editorActiveTabBackground: 'var(--sheet)',
						editorActiveTabIndicatorTopColor: 'transparent',
						editorTabBarBackground: 'var(--sunk)',
					});
				},
			},
			description:
				'Open Conduit turns whatever happens (an issue, a message, an alert, a schedule) into durable Work, and sees it through with agents, scripts and people.',
			social: [
				{ icon: 'github', label: 'GitHub', href: 'https://github.com/open-conduit/open-conduit' },
			],
			editLink: {
				baseUrl: 'https://github.com/open-conduit/open-conduit/edit/main/site/',
			},
			sidebar: [
				{
					label: 'Start here',
					items: [
						{ label: 'What Open Conduit does', slug: 'start/overview' },
						{ label: 'Install', slug: 'start/install' },
						{ label: 'Quick start', slug: 'start/quick-start' },
						{ label: 'Point your agent here', slug: 'start/agents' },
						{ label: 'How it compares', slug: 'start/compare' },
						{ label: 'Security model', slug: 'start/security' },
						{ label: 'Glossary', slug: 'start/glossary' },
					],
				},
				{
					label: 'Workflows',
					items: [
						{ label: 'GitHub engineering', slug: 'workflows/github' },
						{ label: 'Linear and Jira', slug: 'workflows/linear-jira' },
						{ label: 'Pull request review', slug: 'workflows/review-bot' },
						{ label: 'Slack support', slug: 'workflows/slack' },
						{ label: 'Email', slug: 'workflows/email' },
						{ label: 'Scheduled jobs', slug: 'workflows/scheduled-jobs' },
						{ label: 'Introspection', slug: 'workflows/introspection' },
						{ label: 'Human decisions', slug: 'workflows/human-decisions' },
						{ label: 'Agents asking agents', slug: 'workflows/delegation' },
						{ label: 'Observed sources', slug: 'workflows/observed-sources' },
						{ label: 'Incidents and errors', slug: 'workflows/incidents' },
						{ label: 'Fix red CI on main', slug: 'workflows/red-ci' },
						{ label: 'Weekly cost review', slug: 'workflows/spend-review' },
						{ label: 'Slack to PR', slug: 'workflows/slack-to-pr' },
						{ label: 'Dependency upgrades', slug: 'workflows/dependency-upgrades' },
						{ label: 'Acknowledge outside issues', slug: 'workflows/acknowledge-issues' },
						{ label: 'Multi-repo changes', slug: 'workflows/multi-repo' },
					],
				},
				{
					label: 'Guides',
					items: [
						{ label: 'Configuration and secrets', slug: 'guides/configuration' },
						{ label: 'Give agents their own GitHub account', slug: 'guides/github-bot' },
						{ label: 'Run agents on Codex', slug: 'guides/codex' },
						{ label: 'Run agents on Antigravity', slug: 'guides/antigravity' },
						{ label: 'Coming from Symphony', slug: 'guides/from-symphony' },
						{ label: 'Use models from other providers', slug: 'guides/third-party-models' },
						{ label: 'Toolbelt-only agents on any model', slug: 'guides/chat-completions' },
						{ label: 'Add tools from MCP servers', slug: 'guides/mcp-servers' },
						{ label: 'Sandbox your agents', slug: 'guides/sandboxes' },
						{ label: 'Run agents on another machine', slug: 'guides/remote-runners' },
						{ label: 'Run it in the background', slug: 'guides/background-service' },
						{ label: 'Share it with a team', slug: 'guides/team' },
						{ label: 'Run it on a cluster', slug: 'guides/headless' },
						{ label: 'Run it on Amazon Bedrock', slug: 'guides/bedrock' },
						{ label: 'Standbys on PostgreSQL', slug: 'guides/postgres' },
						{ label: 'Watch and steer runs', slug: 'guides/operating' },
						{ label: 'Cap spend and attempts', slug: 'guides/budgets' },
						{ label: 'Backups and recovery', slug: 'guides/backups' },
						{ label: 'Build your first extension', slug: 'guides/first-extension' },
						{ label: 'Build your first extension in TypeScript', slug: 'guides/first-extension-typescript' },
					],
				},
				{
					label: 'Reference',
					items: [
						{ label: 'Command line', slug: 'reference/cli' },
						{ label: 'Configuration', slug: 'reference/config' },
						{ label: 'Toolbelt operations', slug: 'reference/operations' },
						{ label: 'Management HTTP API', slug: 'reference/http-api' },
						{ label: 'Extensions', slug: 'reference/extensions' },
						{ label: 'Platforms and files', slug: 'reference/platforms' },
						{ label: 'Usage telemetry', slug: 'reference/telemetry' },
						{ label: 'Licensing', slug: 'reference/licensing' },
						{ label: 'Getting help', slug: 'reference/help' },
					],
				},
				{
					label: 'Architecture',
					collapsed: true,
					items: [
						{ label: 'About these pages', slug: 'architecture' },
						{ label: 'Core principles', slug: 'architecture/principles' },
						{ label: 'The core in one page', slug: 'architecture/core' },
						{ label: 'Performance', slug: 'architecture/performance' },
						{
							label: 'Design decisions',
							collapsed: true,
							items: [
								{ label: 'B01 Package boundaries', slug: 'architecture/packages' },
								{ label: 'B02 Storage contracts', slug: 'architecture/domain-storage' },
								{ label: 'B03 Extension contracts', slug: 'architecture/extensions' },
								{ label: 'B04 Runtime semantics', slug: 'architecture/runtime-semantics' },
								{ label: 'B05 Configuration and management', slug: 'architecture/config-management' },
								{ label: 'B06 Contracts and checks', slug: 'architecture/contracts-gate' },
								{ label: 'B07 Workspaces', slug: 'architecture/workspaces' },
								{ label: 'B08 Extension protocol', slug: 'architecture/extension-protocol' },
								{ label: 'B09 Sandboxes and containers', slug: 'architecture/sandboxes' },
								{ label: 'B10 Package ownership', slug: 'architecture/package-ownership' },
								{ label: 'B11 Active time', slug: 'architecture/active-time-budget' },
								{ label: 'B12 Resource access', slug: 'architecture/resource-access' },
								{ label: 'B13 What a site keeps', slug: 'architecture/site-stores' },
							],
						},
						{
							label: 'Runtime',
							collapsed: true,
							items: [
								{ label: 'SQLite and artifacts', slug: 'architecture/sqlite-artifacts' },
								{ label: 'Artifact providers', slug: 'architecture/artifact-providers' },
								{ label: 'Backup bundles', slug: 'architecture/backup-bundles' },
								{ label: 'Event ingress', slug: 'architecture/event-ingress' },
								{ label: 'Routing and Work lifecycle', slug: 'architecture/routing-lifecycle' },
								{ label: 'Execution scheduling', slug: 'architecture/execution-scheduling' },
								{ label: 'Timers and waits', slug: 'architecture/timers-waits' },
								{ label: 'Toolbelt and management', slug: 'architecture/toolbelt-management' },
								{ label: 'Shell executor', slug: 'architecture/shell-executor' },
								{ label: 'Telemetry and run history', slug: 'architecture/observability-history' },
								{ label: 'Daemon and drills', slug: 'architecture/daemon-core-gate' },
							],
						},
						{
							label: 'Workloads and integrations',
							collapsed: true,
							items: [
								{ label: 'GitHub', slug: 'architecture/github-extension' },
								{ label: 'Claude Code executor', slug: 'architecture/claude-code-executor' },
								{ label: 'Codex executor', slug: 'architecture/codex-executor' },
								{ label: 'Antigravity executor', slug: 'architecture/antigravity-executor' },
								{ label: 'Chat Completions executor', slug: 'architecture/chat-completions-executor' },
								{ label: 'MCP bridge', slug: 'architecture/mcp-bridge' },
								{ label: 'Engineering tools', slug: 'architecture/engineering-tools' },
								{ label: 'AWS', slug: 'architecture/aws-extension' },
								{ label: 'Slack', slug: 'architecture/slack-extension' },
								{ label: 'Email', slug: 'architecture/email-extension' },
								{ label: 'Scheduled jobs', slug: 'architecture/schedule-extension' },
								{ label: 'Introspection', slug: 'architecture/issue-reporting' },
								{ label: 'Observed sources', slug: 'architecture/observe-extension' },
								{ label: 'Webhooks', slug: 'architecture/webhook-extension' },
								{ label: 'Operator setup', slug: 'architecture/operator-setup' },
								{ label: 'Setup sessions', slug: 'architecture/setup-sessions' },
								{ label: 'Installed integrations', slug: 'architecture/installed-integrations' },
								{ label: 'Backup and recovery', slug: 'architecture/recovery' },
								{ label: 'Extension packaging', slug: 'architecture/extension-packaging' },
							],
						},
					],
				},
			],
		}),
	],
});
