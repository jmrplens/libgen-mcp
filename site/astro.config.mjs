import { execFileSync } from "node:child_process";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { defineConfig } from "astro/config";
import starlight from "@astrojs/starlight";
import starlightLinksValidator from "starlight-links-validator";
import rehypeMermaid from "rehype-mermaid";

import { devMarkdown } from "./src/lib/dev-markdown.mjs";
import {
	readReleaseValues,
	readReleaseVersion,
	remarkReleaseVersion,
} from "./src/lib/release-version.mjs";
import { rehypeWideTables } from "./src/lib/wide-tables.mjs";

const siteDescription =
	"Open-source MCP server in Go to search, cite and read books and papers across the Library Genesis catalog and open-access sources. No account required.";

// --- Identity, URLs and structured-data ids ------------------------------
const siteUrl = "https://docs.jmrp.io";
const basePath = "/libgen-mcp";
const fullUrl = `${siteUrl}${basePath}`;
const repositoryUrl = "https://github.com/jmrplens/libgen-mcp";
const authorUrl = "https://jmrp.io";
const socialImageUrl = `${fullUrl}/og.png`;
const authorId = `${authorUrl}/#person`;
const websiteId = `${fullUrl}/#website`;
const softwareId = `${repositoryUrl}#software`;
const sourceCodeId = `${repositoryUrl}#source-code`;
const socialImageAlt =
	"libgen-mcp: search, read and download books and papers from Library Genesis, plus open-access discovery, over MCP";

// Product version, single-sourced from the repo-root VERSION file. Read
// strictly: the pages write it wherever they show how to pin the current
// release (remarkReleaseVersion), so a build without it has nothing honest to
// print there and stops.
const softwareVersion = readReleaseVersion(
	new URL("../VERSION", import.meta.url),
);

// The title the registry and every package channel publish this server under.
const registryTitle = (() => {
	try {
		return JSON.parse(
			readFileSync(new URL("../server.json", import.meta.url), "utf8"),
		).title;
	} catch {
		return undefined;
	}
})();

// The versioned release page: `releases/latest` answers with a redirect, and a
// URL in structured data should name the destination rather than a hop.
const releaseUrl = softwareVersion
	? `https://github.com/jmrplens/libgen-mcp/releases/tag/v${softwareVersion}`
	: "https://github.com/jmrplens/libgen-mcp/releases/latest";

const socialImage = {
	"@type": "ImageObject",
	url: socialImageUrl,
	width: 1200,
	height: 630,
};

// Freshness signals for the SoftwareApplication node. `datePublished` is the
// first public release (v1.0.0, 2026-07-19) and is intentionally fixed. To avoid
// stamping a false "modified today" on every rebuild, `dateModified` tracks the
// last repository change (HEAD commit date), falling back to build time only when
// git history is unavailable.
const datePublished = "2026-07-19";
const dateModified = (() => {
	try {
		return execFileSync("git", ["log", "-1", "--format=%cI"], {
			encoding: "utf8",
		})
			.trim()
			.slice(0, 10);
	} catch {
		return new Date().toISOString().slice(0, 10);
	}
})();

// Human-readable capability list and requirements. These feed AI "what can it
// do?" and "what do I need?" queries directly from structured data.
const featureList = [
	"Federated search for books, papers, comics, magazines and standards across the Library Genesis catalog and open-access sources",
	"Four MCP tools: search, get_details, download, read",
	"Open access first: articles resolve through Unpaywall, OpenAlex, Europe PMC, bioRxiv/medRxiv, the RFC Editor, NIST, Schloss Dagstuhl, the ACL Anthology, Zenodo, SciELO, the FAO Knowledge Repository, Internet Archive Scholar, CORE, the publisher's Crossref-deposited link and OAPEN before any shadow-library fallback",
	"Books by ISBN only from openly licensed and public-domain sources, which refuse what they may not redistribute: OAPEN identifiers are confirmed, lending-restricted Internet Archive scans and permission-hosted Gutenberg records are skipped",
	"Twenty-one download sources in a fixed chain with transparent per-source failover",
	"Automatic mirror discovery, caching and transparent failover",
	"Single cross-platform static Go binary (Linux, macOS, Windows; amd64 and arm64)",
	"stdio and streamable HTTP transports; no account or API key required",
];
const softwareRequirements =
	"None: a single static binary; Go 1.27+ only to build from source.";

// Site-wide JSON-LD @graph: the stable Person / WebSite / SoftwareApplication /
// SourceCode nodes that per-page TechArticle + BreadcrumbList nodes link into.
// --- Canonical identity --------------------------------------------------
// The `#person` entity is no longer restated here; it is fetched from its
// single source of truth on jmrp.io and spliced into the graph verbatim. Every
// property this site used to hand-copy (jobTitle, description, image, sameAs,
// alternateName) had to be kept in sync by hand across five project sites, and
// it drifted: two ended up publishing values that contradicted the canonical
// node, one an avatar URL that had started returning 404.
//
// Fetched from raw.githubusercontent.com rather than https://jmrp.io on
// purpose: this build runs on a CI runner, and jmrp.io sits behind Cloudflare,
// CrowdSec and a MikroTik bouncer, where a blocked runner IP would silently
// degrade this site to a stale snapshot. GitHub serves the same bytes and is
// already a hard dependency of the build: the checkout comes from it.
const CANONICAL_IDENTITY_URL =
	"https://raw.githubusercontent.com/jmrplens/jmrp.io/main/public/identity/person.jsonld";

// There is NO committed fallback, and that is the point (2026-09-15). The
// snapshot that used to sit here was a second copy of the canonical document,
// refreshed by a commit into this repository every time the original changed,
// which is the very hand-sync this arrangement exists to remove. Fetching was
// always the primary path; the copy only added history noise and something
// that could drift.
//
// A build that cannot read the canonical document now FAILS instead of
// publishing an identity it could not verify. That costs little: the document
// is served by the same host the checkout came from, so unreachable means
// there is no build to ship either way.

//
// Unreachable is not the same as busy, though. Every astro command loads this
// file, so one CI job asks for the document several times, and a single 503
// among them failed the job. An answer that says "try again" (429 or a 5xx) and
// a request that got no answer are asked again; any other status, and a
// document that is not the Person node, fail at once.
const IDENTITY_RETRY_DELAYS_MS = [2_000, 5_000, 10_000];

async function fetchIdentityDocument() {
	for (let attempt = 0; ; attempt++) {
		let failure;
		try {
			const response = await fetch(CANONICAL_IDENTITY_URL, {
				signal: AbortSignal.timeout(10_000),
			});
			if (response.ok) {
				return await response.json();
			}
			failure = new Error(`HTTP ${response.status}`);
			if (response.status !== 429 && response.status < 500) {
				throw failure;
			}
		} catch (error) {
			// A refusal and a body that is not JSON will not change on a retry.
			if (error === failure || error instanceof SyntaxError) {
				throw error;
			}
			failure = error;
		}
		if (attempt === IDENTITY_RETRY_DELAYS_MS.length) {
			throw failure;
		}
		await new Promise((resolve) =>
			setTimeout(resolve, IDENTITY_RETRY_DELAYS_MS[attempt]),
		);
	}
}

const identityDocument = await fetchIdentityDocument()
	.then((document) => {
		// Parsing is not verifying: an error page can be valid JSON, and so is
		// `{}`. Without this, a document that parsed but is not the Person node
		// was spliced into the graph verbatim, leaving an entity with no `@id`
		// and no `@type`. The shape is checked, not the id: hard-coding the
		// canonical id here would put back the copy this arrangement removed.
		const id = document?.["@id"];
		if (document?.["@type"] !== "Person" || typeof id !== "string" || !id) {
			throw new Error(
				`the document is not a Person node ` +
					`(@type=${JSON.stringify(document?.["@type"])}, ` +
					`@id=${JSON.stringify(id)})`,
			);
		}
		return document;
	})
	.catch((error) => {
		throw new Error(
			`[identity] Canonical Person entity unusable: ` +
				`${error.message}. The build stops here on purpose: this ` +
				`site publishes the canonical identity or it does not build.`,
			{ cause: error },
		);
	});

// `@context` is stripped: the document is standalone, but here it becomes one
// node of a graph that already declares the context once. Filtered rather
// than rest-destructured so no unused binding is left for linters to flag.
const canonicalPerson = Object.fromEntries(
	Object.entries(identityDocument).filter(([key]) => key !== "@context"),
);

/**
 * Topics specific to this project, kept alongside the canonical expertise list
 * rather than replacing it. `knowsAbout` is multi-valued, so the two sets merge
 * instead of conflicting, which is why these may stay local while the
 * single-valued properties above may not. The full original set is listed, not
 * just the entries the canonical lacks, so this site keeps asserting its own
 * topics even if the canonical list changes.
 */
const projectTopics = [
	{
		"@type": "Thing",
		name: "Model Context Protocol",
		"@id": "http://www.wikidata.org/entity/Q133436854",
	},
	{
		"@type": "Thing",
		name: "Go",
		"@id": "http://www.wikidata.org/entity/Q37227",
	},
	{
		"@type": "Thing",
		name: "Library Genesis",
		"@id": "http://www.wikidata.org/entity/Q22017206",
	},
	{
		"@type": "Thing",
		name: "Programming tool",
		"@id": "http://www.wikidata.org/entity/Q1077784",
	},
	{
		"@type": "Thing",
		name: "Open access",
		"@id": "http://www.wikidata.org/entity/Q232932",
	},
	{
		"@type": "Thing",
		name: "Digital library",
		"@id": "http://www.wikidata.org/entity/Q212805",
	},
];

/**
 * Reads a `knowsAbout` entry's label, which may be a string or a Thing.
 *
 * @param {string | { name?: string }} topic - Entry from a `knowsAbout` array.
 * @returns {string} The entry's label.
 */
const topicName = (topic) =>
	typeof topic === "string" ? topic : (topic.name ?? "");

/**
 * Canonical topics first, then this project's own, de-duplicated by label
 * (case-insensitively). Canonical entries win a collision because they carry a
 * verified Wikidata `@id`.
 */
const personNode = (() => {
	const canonical = /** @type {(string | { name?: string })[]} */ (
		canonicalPerson.knowsAbout ?? []
	);
	const seen = new Set(canonical.map((t) => topicName(t).toLowerCase()));
	return {
		...canonicalPerson,
		knowsAbout: [
			...canonical,
			...projectTopics.filter((t) => !seen.has(topicName(t).toLowerCase())),
		],
	};
})();

const jsonLd = JSON.stringify({
	"@context": "https://schema.org",
	"@graph": [
		// The canonical Person entity, fetched at build time (see the
		// "Canonical identity" block above). Spliced verbatim so this document
		// and jmrp.io describe the same node with the same values, instead of
		// two hand-maintained copies that drift.
		personNode,
		{
			"@type": "WebSite",
			"@id": websiteId,
			name: "libgen-mcp",
			url: `${fullUrl}/`,
			description: siteDescription,
			inLanguage: ["en", "es"],
			image: socialImage,
			publisher: { "@id": authorId },
			about: { "@id": softwareId },
			// No SearchAction: site search is Pagefind, which only opens from the
			// search button. There is no `?q=` entry point to advertise, and Google
			// retired the sitelinks searchbox rich result in 2024, so declaring one
			// would be a claim nothing honours.
		},
		{
			"@type": "SoftwareApplication",
			"@id": softwareId,
			name: "libgen-mcp",
			// Three other GitHub projects are also called "libgen-mcp". The registry
			// id is the only globally unique handle this server has, so it is
			// declared alongside the names an engine is likely to see.
			// registryTitle is the title the MCP registry, the npm/PyPI/NuGet
			// packages and LobeHub publish this server under, read from server.json
			// so it cannot lag a rename again: it said "Library Genesis MCP Server"
			// for a release after every listing had moved on. That older title is
			// kept, since listings nobody has refreshed still show it.
			alternateName: [
				"LibGen MCP",
				"libgen-mcp (Go)",
				...(registryTitle ? [registryTitle] : []),
				"Library Genesis MCP Server",
			],
			identifier: "io.github.jmrplens/libgen-mcp",
			...(softwareVersion ? { softwareVersion } : {}),
			applicationCategory: "DeveloperApplication",
			applicationSubCategory: "Search Tools",
			operatingSystem: "Windows, macOS, Linux",
			// programmingLanguage and codeRepository are deliberately absent here:
			// schema.org scopes both to SoftwareSourceCode, so on a
			// SoftwareApplication they are domain errors on every page of the site.
			// The SoftwareSourceCode node below carries them, and links back via
			// targetProduct; `keywords` and `url` keep the Go/GitHub signal on this
			// node without inventing a property that does not belong to it.
			url: repositoryUrl,
			downloadUrl: releaseUrl,
			installUrl: `${fullUrl}/getting-started/`,
			// Track the current release so this never lags behind softwareVersion.
			releaseNotes: releaseUrl,
			softwareHelp: {
				"@type": "CreativeWork",
				name: "libgen-mcp documentation",
				url: `${fullUrl}/`,
			},
			image: socialImage,
			// The same IRI jmrp.io and the other project sites state for this @id:
			// OSI's current address for the license, which the old /licenses/MIT
			// answers 301 to. The identifier, not the fetch, is what has to match.
			license: "https://opensource.org/license/MIT",
			isAccessibleForFree: true,
			datePublished,
			dateModified,
			softwareRequirements,
			featureList,
			description:
				"MCP server for federated search, citation and reading of books, research papers, comics, magazines and standards across the Library Genesis catalog and open-access sources. No account required.",
			keywords:
				"Model Context Protocol, MCP, Library Genesis, libgen, books, research papers, AI assistants, Go",
			// The two subjects this software is about, as Wikidata entities. An
			// engine that has never heard of libgen-mcp has certainly heard of
			// these, which is what lets it place an unknown tool in a known field.
			about: [
				{
					"@type": "Thing",
					name: "Library Genesis",
					"@id": "http://www.wikidata.org/entity/Q22017206",
				},
				{
					"@type": "Thing",
					name: "Model Context Protocol",
					"@id": "http://www.wikidata.org/entity/Q133436854",
				},
			],
			// No aggregateRating or review: the SoftwareApplication rich result wants
			// one, but there is no legitimate source for either here (GitHub stars
			// are not ratings), so the result stays ineligible rather than invented.
			offers: {
				"@type": "Offer",
				price: "0",
				priceCurrency: "USD",
				availability: "https://schema.org/InStock",
				url: releaseUrl,
			},
			author: { "@id": authorId },
			// Same three agents jmrp.io/projects/ emits for this @id, so the merged
			// node states one consistent set instead of a partial one per document.
			creator: { "@id": authorId },
			maintainer: { "@id": authorId },
			// Every listing that carries this server, so an engine resolving the
			// name lands on the same entity wherever it finds it. Each one names the
			// entity itself, and none is a redirect: the registry entry is the
			// server's own `versions/latest` record rather than a substring search
			// (which took 37 s and listed v1.0.0 first), and pkg.go.dev is the /v2
			// module path, since the unsuffixed one stops at v1.7.3.
			sameAs: [
				`${fullUrl}/`,
				repositoryUrl,
				"https://registry.modelcontextprotocol.io/v0.1/servers/io.github.jmrplens%2Flibgen-mcp/versions/latest",
				"https://www.npmjs.com/package/@jmrp.io/libgen-mcp",
				"https://pypi.org/project/libgen-mcp/",
				"https://www.nuget.org/packages/libgen-mcp",
				"https://pkg.go.dev/github.com/jmrplens/libgen-mcp/v2",
				"https://github.com/jmrplens/libgen-mcp/pkgs/container/libgen-mcp",
				"https://hub.docker.com/r/jmrplens/libgen-mcp",
				"https://mcp.so/servers/libgen-mcp-d62341",
				"https://lobehub.com/mcp/jmrplens-libgen-mcp",
				"https://grok-build.directory/plugins/libgen-mcp",
				"https://glama.ai/mcp/servers/jmrplens/libgen-mcp",
				"https://deepwiki.com/jmrplens/libgen-mcp",
				"https://verifymcp.io/servers/jmrplens-libgen-mcp/libgen",
			],
		},
		{
			"@type": "SoftwareSourceCode",
			"@id": sourceCodeId,
			name: "libgen-mcp source code",
			codeRepository: repositoryUrl,
			programmingLanguage: "Go",
			runtimePlatform: "Windows, macOS, Linux",
			license: "https://opensource.org/license/MIT",
			isPartOf: { "@id": softwareId },
			// The forward edge to the product; `isPartOf` alone only points back.
			targetProduct: { "@id": softwareId },
			author: { "@id": authorId },
			// Same three agents jmrp.io/projects/ emits for this @id, so the merged
			// node states one consistent set instead of a partial one per document.
			creator: { "@id": authorId },
			maintainer: { "@id": authorId },
		},
	],
});

export default defineConfig({
	site: siteUrl,
	base: "/libgen-mcp",
	// Starlight forced this strategy up to 0.42 and follows Astro's default,
	// `attribute`, since 0.43. The stylesheets in src/styles were written against
	// it: `:where()` adds nothing to a selector, where `[data-astro-cid-…]` adds a
	// class's weight to every rule Starlight leaves outside its cascade layers,
	// and one of those then outranked splash-menu.css and pushed the landings
	// 150px off centre.
	scopedStyleStrategy: "where",
	// Pages that moved. GitHub Pages cannot answer with a 301, so each old URL is
	// built as a page that refreshes to the new one. A source is relative to
	// `base` and a destination is not: Astro writes it into the page verbatim,
	// so it carries the base and the trailing slash the pages are served under.
	// A meta refresh drops the fragment, so an old link to a section of the
	// installation page lands on the overview, which links every channel.
	redirects: {
		"/installation": "/libgen-mcp/install/overview/",
		"/es/installation": "/libgen-mcp/es/install/overview/",
	},
	// Mermaid is rendered to inline SVG at build time. astro-mermaid did it in the
	// browser, which cost ~199 KB gzip over ~35 requests on each of the four
	// diagram pages, shipped ~2.7 MB of unreachable diagram types (cytoscape,
	// katex, gantt, c4…) for two flowcharts, and left crawlers reading the raw
	// DSL inside <pre class="mermaid"> instead of a picture or any text. Rendering
	// here costs a headless Chromium at build time and nothing at all at runtime.
	markdown: {
		// A remark plugin, so the release number is in place before Expressive
		// Code (a rehype plugin) highlights a fenced block and before a link URL
		// is percent-encoded. See src/lib/release-version.mjs.
		remarkPlugins: [
			[
				remarkReleaseVersion,
				{ values: readReleaseValues(new URL("../", import.meta.url)) },
			],
		],
		rehypePlugins: [
			// BEFORE rehypeMermaid, deliberately: at this point a diagram is still
			// a fenced code block, so its markup cannot be mistaken for a content
			// table. Moving this after rehypeMermaid would hand it the rendered
			// SVG instead.
			rehypeWideTables,
			[
				rehypeMermaid,
				{
					strategy: "inline-svg",
					// The SVG is baked once, so it cannot follow the theme toggle on its
					// own. Emit it in neutral light colours and let custom.css repaint it
					// for dark mode through CSS variables: no JS, no second render, and
					// the switch stays instant.
					mermaidConfig: {
						theme: "base",
						themeVariables: {
							background: "transparent",
							textColor: "#1f2328",
							primaryColor: "#f6f8fa",
							primaryTextColor: "#1f2328",
							primaryBorderColor: "#d1d9e0",
							lineColor: "#59636e",
							secondaryColor: "#f6f8fa",
							tertiaryColor: "#ffffff",
							mainBkg: "#f6f8fa",
							nodeBorder: "#d1d9e0",
							clusterBkg: "#ffffff",
							clusterBorder: "#d1d9e0",
							edgeLabelBackground: "#ffffff",
							fontSize: "15px",
						},
					},
				},
			],
		],
	},
	integrations: [
		// Serves each page's Markdown copy under `astro dev`; in a build they
		// are written to dist by scripts/emit-page-markdown.mjs instead.
		devMarkdown({
			root: fileURLToPath(new URL(".", import.meta.url)),
			base: basePath,
		}),
		starlight({
			title: "LibGen MCP",
			// Restores the mobile menu button on the two splash landings, which
			// Starlight builds without a sidebar. See src/routeData.ts.
			routeMiddleware: "./src/routeData.ts",
			description: siteDescription,
			expressiveCode: {
				// Otherwise the code-block stylesheet is emitted as a <link> inside
				// <body>, mid-content; it blocks render of everything after it and
				// flashes unstyled code blocks. Inlining it puts the styles in <head>.
				emitExternalStylesheet: false,
			},
			plugins: [
				starlightLinksValidator({
					errorOnRelativeLinks: false,
					errorOnFallbackPages: false,
				}),
			],
			components: {
				// Per-page structured data (TechArticle / BreadcrumbList) and per-page
				// Twitter card tags, layered on top of the default head.
				Head: "./src/components/Head.astro",
				// Adds a human-visible maintainer block below the default footer,
				// corroborating the Person node in the site-wide @graph.
				Footer: "./src/components/Footer.astro",
				// Keeps the theme toggle and EN/ES language select visible in the
				// header below the `md` breakpoint, where Starlight otherwise hides the
				// whole header right-group.
				Header: "./src/components/Header.astro",
				// Inlines the brand mark so the palette can paint it, and sets the
				// header's brand presence. Replaces the `logo` option, which renders an
				// <img> that cannot follow the theme toggle.
				SiteTitle: "./src/components/SiteTitle.astro",
				// Supplies the landing hero's figure as inline markup, so the palette
				// paints the mark and the brand SVG has one copy rather than one per
				// locale.
				Hero: "./src/components/Hero.astro",
				// Mounts the page actions: under the sticky table-of-contents bar on a
				// phone, above "On this page" on desktop.
				PageSidebar: "./src/components/PageSidebar.astro",
				// Renders the page title, then the chip row its frontmatter declares.
				PageTitle: "./src/components/PageTitle.astro",
			},
			favicon: "/favicon.svg",
			head: [
				{
					tag: "link",
					attrs: {
						rel: "icon",
						type: "image/png",
						href: "/libgen-mcp/favicon.png",
						sizes: "any",
					},
				},
				// GitHub Pages cannot send X-Robots-Tag, and without the meta
				// equivalent both Google's AI surfaces and Bing fall back to a
				// truncated snippet and a thumbnail-sized image. Everything here is
				// public documentation, so grant the full length explicitly.
				{
					tag: "meta",
					attrs: {
						name: "robots",
						content:
							"index, follow, max-snippet:-1, max-image-preview:large, max-video-preview:-1",
					},
				},
				// llms.txt is discovered at the *origin* root, which this project does
				// not own: docs.jmrp.io is the custom domain of the shared user site,
				// whose root belongs to the jmrplens/jmrplens.github.io repository.
				// Without a link from the pages themselves, /libgen-mcp/llms.txt is
				// unreachable except by guessing the base-path variant.
				{
					tag: "link",
					attrs: {
						rel: "alternate",
						type: "text/plain",
						href: "/libgen-mcp/llms.txt",
						title: "llms.txt",
					},
				},
				{
					tag: "meta",
					attrs: {
						property: "og:image",
						content: socialImageUrl,
					},
				},
				{
					tag: "meta",
					attrs: { property: "og:image:alt", content: socialImageAlt },
				},
				{
					tag: "meta",
					attrs: { property: "og:image:type", content: "image/png" },
				},
				{
					tag: "meta",
					attrs: { property: "og:image:width", content: "1200" },
				},
				{
					tag: "meta",
					attrs: { property: "og:image:height", content: "630" },
				},
				{
					tag: "meta",
					attrs: { name: "twitter:card", content: "summary_large_image" },
				},
				{
					tag: "meta",
					attrs: {
						name: "twitter:image",
						content: socialImageUrl,
					},
				},
				{
					tag: "meta",
					attrs: { name: "twitter:image:alt", content: socialImageAlt },
				},
				// Author
				{
					tag: "meta",
					attrs: { name: "author", content: "José Manuel Requena Plens" },
				},
				// Search Console and Bing Webmaster ownership. Verifying the host
				// root at docs.jmrp.io covers this sub-path, but a sub-path
				// registered as a property in its own right (which is what lets you
				// see this project's queries and sitemap status separately) has to
				// carry the tag itself. Same tokens as the hub and the sibling docs
				// sites, so all three verify against one account.
				{
					tag: "meta",
					attrs: {
						name: "google-site-verification",
						content: "4Hx_PJ1seU_BgKfWpo_FA7_Hkh7GeYVNrvnvzqCjF0Q",
					},
				},
				{
					tag: "meta",
					attrs: {
						name: "msvalidate.01",
						content: "7574EB3B44624C239F14920DBC34EE25",
					},
				},
				// GitHub Pages cannot set response headers, so the policies that do
				// have a <meta> equivalent are declared here. X-Frame-Options,
				// X-Content-Type-Options and Permissions-Policy are header-only and
				// would need the site fronted by a CDN.
				{
					tag: "meta",
					attrs: {
						name: "referrer",
						content: "strict-origin-when-cross-origin",
					},
				},
				// Theme color (brand teal accent)
				{
					tag: "meta",
					attrs: { name: "theme-color", content: "#8a5a12" },
				},
				// rel="me" identity links
				{
					tag: "link",
					attrs: { rel: "me", href: "https://github.com/jmrplens" },
				},
				{
					tag: "link",
					attrs: { rel: "me", href: "https://linkedin.com/in/jmrplens" },
				},
				// JSON-LD structured data (@graph)
				{
					tag: "script",
					attrs: { type: "application/ld+json" },
					content: jsonLd,
				},
			],
			// The profiles a reader might actually follow. They double as visible
			// corroboration of the Person node's sameAs set.
			social: [
				{
					icon: "github",
					label: "GitHub",
					href: "https://github.com/jmrplens/libgen-mcp",
				},
				{
					icon: "mastodon",
					label: "Mastodon",
					href: "https://mstdn.jmrp.io/@jmrplens",
				},
				{
					icon: "linkedin",
					label: "LinkedIn",
					href: "https://www.linkedin.com/in/jmrplens",
				},
			],
			editLink: {
				baseUrl: "https://github.com/jmrplens/libgen-mcp/edit/main/site/",
			},
			lastUpdated: true,
			defaultLocale: "root",
			locales: {
				root: { label: "English", lang: "en" },
				es: { label: "Español", lang: "es" },
			},
			customCss: [
				"./src/styles/theme.css",
				"./src/styles/typography.css",
				"./src/styles/sidebar.css",
				"./src/styles/splash-menu.css",
				"./src/styles/home.css",
				"./src/styles/facts.css",
				"./src/styles/schema-table.css",
				"./src/styles/source-chain.css",
				"./src/styles/tables.css",
				"./src/styles/page-actions.css",
				"./src/styles/page-chips.css",
				"./src/styles/custom.css",
			],
			sidebar: [
				{
					label: "Start",
					translations: { es: "Comenzar" },
					items: [
						{
							slug: "getting-started",
							label: "Getting Started",
							translations: { es: "Primeros pasos" },
						},
						{
							slug: "clients",
							label: "Connect a client",
							translations: { es: "Conectar un cliente" },
						},
						{
							slug: "hosted",
							label: "Hosted endpoint",
							translations: { es: "Endpoint alojado" },
						},
					],
				},
				{
					label: "Install",
					translations: { es: "Instalación" },
					items: [
						{
							slug: "install/overview",
							label: "Overview",
							translations: { es: "Visión general" },
						},
						{
							slug: "install/npm",
							label: "npm",
							translations: { es: "npm" },
						},
						{
							slug: "install/pypi",
							label: "PyPI",
							translations: { es: "PyPI" },
						},
						{
							slug: "install/nuget",
							label: "NuGet",
							translations: { es: "NuGet" },
						},
						{
							slug: "install/homebrew",
							label: "Homebrew",
							translations: { es: "Homebrew" },
						},
						{
							slug: "install/docker",
							label: "Docker",
							translations: { es: "Docker" },
						},
						{
							slug: "install/binary",
							label: "Release binary and Go",
							translations: { es: "Binario de la release y Go" },
						},
						{
							slug: "install/claude-desktop",
							label: "Claude Desktop",
							translations: { es: "Claude Desktop" },
						},
						{
							slug: "install/agent-plugin",
							label: "Agent plugin",
							translations: { es: "Plugin para agentes" },
						},
						{
							slug: "install/winget",
							label: "winget (pending)",
							translations: { es: "winget (pendiente)" },
						},
					],
				},
				{
					label: "Guides",
					translations: { es: "Guías" },
					items: [
						{
							slug: "download-a-paper",
							label: "Download a paper by DOI",
							translations: { es: "Descargar un artículo por DOI" },
						},
						{
							slug: "citations",
							label: "BibTeX and RIS citations",
							translations: { es: "Citas BibTeX y RIS" },
						},
						{
							slug: "use-cases",
							label: "Use cases",
							translations: { es: "Casos de uso" },
						},
					],
				},
				{
					label: "Deploy & operate",
					translations: { es: "Despliegue y operación" },
					items: [
						{
							slug: "http-server-mode",
							label: "HTTP server mode",
							translations: { es: "Modo servidor HTTP" },
						},
						{
							slug: "deploy/reverse-proxy",
							label: "Behind a reverse proxy",
							translations: { es: "Detrás de un proxy inverso" },
						},
						{
							slug: "deploy/service",
							label: "Run as a service",
							translations: { es: "Ejecutarlo como servicio" },
						},
						{
							slug: "deploy/containers",
							label: "Containers and orchestration",
							translations: { es: "Contenedores y orquestación" },
						},
						{
							slug: "deploy/scaling",
							label: "Scaling and capacity",
							translations: { es: "Escalado y capacidad" },
						},
						{
							slug: "security",
							label: "Security model",
							translations: { es: "Modelo de seguridad" },
						},
						{
							slug: "telemetry",
							label: "Telemetry",
							translations: { es: "Telemetría" },
						},
						{
							slug: "troubleshooting",
							label: "Troubleshooting",
							translations: { es: "Solución de problemas" },
						},
					],
				},
				{
					label: "Reference",
					translations: { es: "Referencia" },
					items: [
						{
							slug: "tools",
							label: "Tools",
							translations: { es: "Herramientas" },
						},
						{
							slug: "configuration",
							label: "Configuration",
							translations: { es: "Configuración" },
						},
						{
							slug: "cli",
							label: "Command-line flags",
							translations: { es: "Opciones de la línea de órdenes" },
						},
						{
							slug: "sources",
							label: "Download sources",
							translations: { es: "Fuentes de descarga" },
						},
						{
							slug: "architecture",
							label: "Architecture",
							translations: { es: "Arquitectura" },
						},
						{
							slug: "how-search-works",
							label: "How search works",
							translations: { es: "Cómo funciona la búsqueda" },
						},
						{
							slug: "limitations",
							label: "Known limitations",
							translations: { es: "Limitaciones conocidas" },
						},
						{
							slug: "compatibility",
							label: "Compatibility",
							translations: { es: "Compatibilidad" },
						},
						{
							slug: "benchmarks",
							label: "What it costs to run",
							translations: { es: "Lo que cuesta ejecutarlo" },
						},
						{
							slug: "eval-results",
							label: "LLM eval results",
							translations: { es: "Resultados del eval con LLM" },
						},
						{
							slug: "glossary",
							label: "Glossary",
							translations: { es: "Glosario" },
						},
					],
				},
				{
					label: "Project",
					translations: { es: "Proyecto" },
					items: [
						{
							slug: "comparison",
							label: "Compared with other servers",
							translations: { es: "Comparado con otros servidores" },
						},
						{
							slug: "responsible-use",
							label: "Responsible use",
							translations: { es: "Uso responsable" },
						},
						{
							slug: "privacy",
							label: "Privacy policy",
							translations: { es: "Política de privacidad" },
						},
						{
							slug: "changelog",
							label: "Versions and upgrades",
							translations: { es: "Versiones y actualizaciones" },
						},
						{
							label: "Security policy",
							translations: { es: "Política de seguridad" },
							link: "https://github.com/jmrplens/libgen-mcp/blob/main/SECURITY.md",
							attrs: { target: "_blank", rel: "noopener noreferrer" },
						},
						{
							// The release notes GoReleaser writes for every tag. Linked
							// rather than copied: the changelog page above explains
							// versioning and upgrading, and a list of every release
							// kept by hand here would be a second record of each.
							label: "Release notes",
							translations: { es: "Notas de versión" },
							link: "https://github.com/jmrplens/libgen-mcp/releases",
							attrs: { target: "_blank", rel: "noopener noreferrer" },
						},
					],
				},
			],
		}),
	],
});
