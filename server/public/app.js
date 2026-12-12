'use strict';

/*
 * Homelab Mapper web UI.
 *
 * All data that comes from hosts/agents is treated as untrusted: every value
 * is inserted with textContent (or as a plain property) instead of HTML.
 */

// --- State ----------------------------------------------------------------

const VIEW_STORAGE_KEY = 'homelab-mapper-view';
const SVG_NS = 'http://www.w3.org/2000/svg';

let currentView = loadViewPreference(); // 'grid' | 'diagram'
let lastHostsData = [];
let lastHostsSignature = '';
let pollTimer = null;
let indicatorTimer = null;
let fetchInFlight = false;
let refetchPending = false;
let dataEpoch = 0;
let sessionExpired = false;

// State of the first data load. Until one poll succeeds there are no cards to
// look at, so loading and the first-fetch error are shown in the active view.
let hostsLoadState = 'loading'; // 'loading' | 'error' | 'ready'
let hostsLoadMessage = '';

let filterQuery = '';
let showStopped = true;

// Two-group wiring: the first bus row sits this far below the hub (and the
// cards this far below the last row), rows and gutter lanes are this far
// apart, and the hub's own bottom margin already gives this much room.
const DIAGRAM_BUS_OFFSET = 18;
const DIAGRAM_BUS_STEP = 6;
const DIAGRAM_LANE_STEP = 7;
const DIAGRAM_HUB_GAP = 32;

// Diagram viewport state.
let diagramNeedsFit = true;
let diagramZoom = 1;
let diagramPanX = 0;
let diagramPanY = 0;
let diagramFrame = null;
let diagramFitFrame = null;
let diagramUserAdjusted = false;
// Whether the last wide layout used two groups (four columns); null before
// the first layout.
let diagramLayoutQuad = null;
let panGesture = null;

// host id -> wing column (0-3; see wingColumns). Sticky across routine polls
// so a card never jumps sides; a new id only goes into the shortest column. A
// full rebalance happens on the first layout, on a breakpoint change, when the
// filter changes and when the diagram switches between one and two trunk
// groups.
let diagramWings = new Map();
let diagramWingSignature = ''; // visible set the split was computed for
let diagramWingScope = ''; // breakpoint + filter; a change forces a rebalance
// Set when a font batch finishes loading; cleared once the diagram has been
// rebalanced against it.
let diagramFontsPending = false;

// Cards are kept in place and keyed by host id / container id so a data change
// never throws away (and unselects) text the user is copying elsewhere.
const gridCards = new Map(); // host id -> entry (grid view)
const diagramCards = new Map(); // host id -> entry (diagram view)
let gridEmptyEl = null;
let diagramEmptyEl = null;

// Open container dialog (the values are refreshed in place on every poll).
let openDetail = null; // { hostId, key, name, hostName }
let detailRefs = null;
let detailReturnFocus = null;
let addReturnFocus = null;
let fingerprintReturnFocus = null;
// Open fingerprint dialog: the host it shows and the fingerprint rendered, so
// a poll can refresh it in place and a pending copy can tell it went stale.
let fingerprintHostId = null;
let fingerprintShown = '';

// --- DOM references -------------------------------------------------------

const topbar = document.getElementById('topbar');
const hostsGrid = document.getElementById('hosts-grid');
const diagramContainer = document.getElementById('diagram-container');
const diagramStage = document.getElementById('canvas-stage');
const diagramTransform = document.getElementById('diagram-transform');
const topologyContent = document.getElementById('topology-content');
const topologyWings = document.getElementById('topology-wings');
const topologySvg = document.getElementById('topology-svg');
// Wing columns left to right: group one's left and right wing, then group
// two's. Even indexes hang off the left of their trunk, odd ones the right.
const wingColumns = [
    document.getElementById('wing-left'),
    document.getElementById('wing-right'),
    document.getElementById('wing-left-2'),
    document.getElementById('wing-right-2')
];
const wingLeft = wingColumns[0];
const spineGutters = [
    document.getElementById('spine-gutter'),
    document.getElementById('spine-gutter-2')
];
const serverHub = document.getElementById('server-hub');
const hubManifold = document.getElementById('hub-manifold');
const hubHostsOnline = document.getElementById('hub-hosts-online');
const hubContainersRunning = document.getElementById('hub-containers-running');
const hubIssues = document.getElementById('hub-issues');
const hubIssuesLabel = document.getElementById('hub-issues-label');
const zoomLabel = document.getElementById('zoom-label');

const gridViewBtn = document.getElementById('view-grid-btn');
const diagramViewBtn = document.getElementById('view-diagram-btn');
const filterInput = document.getElementById('filter-input');
const showStoppedBtn = document.getElementById('show-stopped-btn');
const showStoppedLabel = document.getElementById('show-stopped-label');
const pollText = document.getElementById('poll-text');

const addHostBtn = document.getElementById('add-host-btn');
const addModal = document.getElementById('add-host-modal');
const fingerprintModal = document.getElementById('fingerprint-modal');
const fingerprintHost = document.getElementById('fingerprint-host');
const fingerprintAgent = document.getElementById('fingerprint-agent');
const fingerprintValue = document.getElementById('fingerprint-value');
const fingerprintHint = document.getElementById('fingerprint-hint');
const copyFingerprintBtn = document.getElementById('copy-fingerprint-btn');
const closeFingerprintBtn = document.getElementById('close-fingerprint-btn');
const closeAddBtn = document.getElementById('close-add-btn');
const form = document.getElementById('add-host-form');
const formError = document.getElementById('form-error');

const detailModal = document.getElementById('container-detail-modal');
const detailContent = document.getElementById('container-detail-content');
const detailFooterMeta = document.getElementById('detail-footer-meta');

// --- Small helpers --------------------------------------------------------

/**
 * Create a DOM element. Props starting with "on" become event listeners,
 * "text" sets textContent, "dataset" is merged into data-* attributes and
 * everything else is set as a property (or attribute as a fallback).
 */
function el(tag, props = {}, children = []) {
    const node = document.createElement(tag);
    for (const key of Object.keys(props)) {
        const value = props[key];
        if (value === null || value === undefined || value === false) continue;
        if (key === 'text') {
            node.textContent = String(value);
        } else if (key === 'dataset') {
            Object.assign(node.dataset, value);
        } else if (key === 'className') {
            node.className = value;
        } else if (key.startsWith('on') && typeof value === 'function') {
            node.addEventListener(key.slice(2).toLowerCase(), value);
        } else if (key in node) {
            node[key] = value;
        } else {
            node.setAttribute(key, value);
        }
    }
    appendChildren(node, children);
    return node;
}

function svgEl(tag, attrs = {}) {
    const node = document.createElementNS(SVG_NS, tag);
    for (const key of Object.keys(attrs)) {
        node.setAttribute(key, attrs[key]);
    }
    return node;
}

function appendChildren(node, children) {
    if (Array.isArray(children)) {
        for (const child of children) appendChildren(node, child);
        return;
    }
    if (children === null || children === undefined || children === false) return;
    node.appendChild(children instanceof Node ? children : document.createTextNode(String(children)));
}

function setText(node, value) {
    if (!node) return;
    const text = str(value);
    if (node.textContent !== text) node.textContent = text;
}

function str(value) {
    if (typeof value === 'string') return value;
    if (value === null || value === undefined) return '';
    return String(value);
}

function num(value) {
    const n = Number(value);
    return Number.isFinite(n) ? n : 0;
}

function isRecord(value) {
    return value !== null && typeof value === 'object';
}

function clamp(value, min, max) {
    return Math.min(max, Math.max(min, value));
}

function viewPreferenceStorage() {
    try {
        return window.localStorage;
    } catch (e) {
        return null;
    }
}

function loadViewPreference() {
    const storage = viewPreferenceStorage();
    if (!storage) return 'grid';
    try {
        const value = storage.getItem(VIEW_STORAGE_KEY);
        return value === 'diagram' ? 'diagram' : 'grid';
    } catch (e) {
        return 'grid';
    }
}

function saveViewPreference(view) {
    const storage = viewPreferenceStorage();
    if (!storage) return;
    try {
        storage.setItem(VIEW_STORAGE_KEY, view);
    } catch (e) {
        // Storage can be disabled (private mode); the view still works.
    }
}

// --- Icons ----------------------------------------------------------------

function closeIcon(size) {
    const svg = svgEl('svg', {
        width: String(size || 15),
        height: String(size || 15),
        viewBox: '0 0 24 24',
        fill: 'none',
        stroke: 'currentColor',
        'stroke-width': '2.2',
        'stroke-linecap': 'round',
        'aria-hidden': 'true'
    });
    svg.appendChild(svgEl('path', { d: 'M18 6L6 18M6 6l12 12' }));
    return svg;
}

function lockIcon(size) {
    const svg = svgEl('svg', {
        width: String(size || 10),
        height: String(size || 10),
        viewBox: '0 0 24 24',
        fill: 'none',
        stroke: 'currentColor',
        'stroke-width': '2.4',
        'aria-hidden': 'true'
    });
    svg.appendChild(svgEl('rect', { x: '5', y: '11', width: '14', height: '10', rx: '2' }));
    svg.appendChild(svgEl('path', { d: 'M8 11V7a4 4 0 0 1 8 0v4' }));
    return svg;
}

function warningIcon(size) {
    const svg = svgEl('svg', {
        width: String(size || 13),
        height: String(size || 13),
        viewBox: '0 0 24 24',
        fill: 'none',
        stroke: 'currentColor',
        'stroke-width': '2.2',
        'stroke-linecap': 'round',
        'stroke-linejoin': 'round',
        'aria-hidden': 'true'
    });
    svg.appendChild(svgEl('path', { d: 'M12 22s8-4 8-10V5l-8-3-8 3v7c0 6 8 10 8 10z' }));
    svg.appendChild(svgEl('path', { d: 'M12 8v4M12 16h.01' }));
    return svg;
}

function powerIcon(size) {
    const svg = svgEl('svg', {
        width: String(size || 14),
        height: String(size || 14),
        viewBox: '0 0 24 24',
        fill: 'none',
        stroke: 'currentColor',
        'stroke-width': '2',
        'stroke-linecap': 'round',
        'stroke-linejoin': 'round',
        'aria-hidden': 'true'
    });
    svg.appendChild(svgEl('path', { d: 'M18.36 6.64a9 9 0 1 1-12.73 0' }));
    svg.appendChild(svgEl('line', { x1: '12', y1: '2', x2: '12', y2: '12' }));
    return svg;
}

function linkIcon() {
    const svg = svgEl('svg', {
        width: '11',
        height: '11',
        viewBox: '0 0 24 24',
        fill: 'none',
        stroke: 'currentColor',
        'stroke-width': '2.2',
        'stroke-linecap': 'round',
        'stroke-linejoin': 'round',
        'aria-hidden': 'true'
    });
    svg.appendChild(svgEl('path', {
        d: 'M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71'
    }));
    svg.appendChild(svgEl('path', {
        d: 'M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71'
    }));
    return svg;
}

// --- Formatting -----------------------------------------------------------

function formatUptime(seconds) {
    const total = num(seconds);
    if (total <= 0) return '0s';
    const d = Math.floor(total / (3600 * 24));
    const h = Math.floor(total % (3600 * 24) / 3600);
    if (d > 0) return `${d}d ${h}h`;
    const m = Math.floor(total % 3600 / 60);
    return `${h}h ${m}m`;
}

function formatBytes(bytes) {
    const value = num(bytes);
    if (value <= 0) return '0 B';
    const k = 1024;
    const sizes = ['B', 'KB', 'MB', 'GB', 'TB', 'PB'];
    const i = Math.min(Math.floor(Math.log(value) / Math.log(k)), sizes.length - 1);
    return parseFloat((value / Math.pow(k, i)).toFixed(1)) + ' ' + sizes[i];
}

function formatBytesCompact(bytes) {
    return formatBytes(bytes).replace(/\s+/g, '');
}

function formatPercent(value) {
    return num(value).toFixed(1) + '%';
}

function relativeSeconds(seconds) {
    const s = Math.max(0, Math.floor(seconds));
    if (s < 5) return 'just now';
    if (s < 60) return `${s}s`;
    const m = Math.floor(s / 60);
    if (m < 60) return `${m}m`;
    const h = Math.floor(s / 3600);
    const remMin = Math.floor((s % 3600) / 60);
    if (h < 24) return remMin > 0 ? `${h}h ${remMin}m` : `${h}h`;
    const d = Math.floor(s / 86400);
    const remHours = Math.floor((s % 86400) / 3600);
    return remHours > 0 ? `${d}d ${remHours}h` : `${d}d`;
}

function relativeTime(value) {
    let ms = 0;
    if (typeof value === 'number') {
        ms = value;
    } else {
        const text = str(value).trim();
        if (!text) return 'unknown';
        ms = Date.parse(text);
    }
    if (!Number.isFinite(ms) || ms <= 0) return 'unknown';
    const seconds = Math.round((Date.now() - ms) / 1000);
    if (seconds < 5) return 'just now';
    return relativeSeconds(seconds) + ' ago';
}

const STATUS_AGO_RE = /\s+(\d+|less than a)\s*(second|minute|hour|day|week|month|year)s?\s+ago\.?$/i;
const AGO_UNITS = { second: 's', minute: 'm', hour: 'h', day: 'd', week: 'w', month: 'mo', year: 'y' };

function splitStatusTime(status) {
    const text = str(status).trim();
    const match = STATUS_AGO_RE.exec(text);
    if (!match) return { base: text, ago: '' };
    const amount = match[1].toLowerCase() === 'less than a' ? '<1' : match[1];
    return {
        base: text.slice(0, match.index).trim(),
        ago: amount + AGO_UNITS[match[2].toLowerCase()]
    };
}

function firstPort(ports) {
    const first = str(ports).split(',').map(part => part.trim()).filter(Boolean)[0];
    if (!first) return '';
    const match = /^(?:tcp|udp):(\d+)$/i.exec(first);
    return match ? ':' + match[1] : first;
}

function containerName(container) {
    let raw = container && container.names;
    if (Array.isArray(raw)) raw = raw[0];
    const name = str(raw).trim().replace(/^\/+/, '');
    if (name) return name;
    const id = str(container && container.container_id).trim();
    return id ? id.substring(0, 8) : 'unnamed';
}

function containerKey(container) {
    const id = str(container && container.container_id).trim();
    return id || 'name:' + containerName(container);
}

function containerSub(container) {
    const state = str(container.state).toLowerCase();
    if (state === 'running') {
        const parts = [];
        const port = firstPort(container.ports);
        if (port) parts.push(port);
        parts.push(formatBytes(container.memory_usage));
        return parts.join(' \u00b7 ');
    }
    const split = splitStatusTime(container.status_str);
    const base = split.base ? split.base.toLowerCase() : state;
    if (state === 'restarting' || state === 'dead') return base || state;
    if (!base) return state;
    return split.ago ? `${base} \u00b7 ${split.ago} ago` : base;
}

function stateClass(state) {
    const known = ['running', 'exited', 'restarting', 'paused', 'created', 'dead'];
    return known.indexOf(state) === -1 ? 'unknown' : state;
}

// Only containers that are quietly stopped count as "stopped". Restarting and
// dead containers are the ones an operator must keep seeing, so they never hide
// behind the "Show stopped" toggle.
const STOPPED_STATES = new Set(['exited', 'created', 'paused']);

function isStoppedContainer(container) {
    return STOPPED_STATES.has(str(container.state).toLowerCase());
}

/**
 * Prefer the distribution (gopsutil's platform, e.g. "ubuntu") over the kernel
 * name (os, e.g. "linux") when the agent reports both.
 */
function hostOsName(host) {
    const platform = str(host.platform).trim();
    if (platform) return platform;
    return str(host.os).trim();
}

function dotClass(state) {
    if (state === 'running') return 'run';
    if (state === 'restarting' || state === 'dead') return 'danger';
    return 'neutral';
}

function stateLabel(state) {
    const text = str(state).trim();
    if (!text) return 'Unknown';
    return text.charAt(0).toUpperCase() + text.slice(1);
}

// --- Icons: container images and host platforms ----------------------------

const ICON_CDN = 'https://cdn.jsdelivr.net/gh/homarr-labs/dashboard-icons/png';

const CONTAINER_ICON = 'data:image/svg+xml;utf8,' + encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="#8b949e"' +
    ' stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round">' +
    '<path d="M3 8l9-5 9 5v8l-9 5-9-5z"/><path d="M3 8l9 5 9-5"/><path d="M12 13v8"/></svg>'
);

const GENERIC_SERVER_ICON = 'data:image/svg+xml;utf8,' + encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="#8b949e"' +
    ' stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round">' +
    '<rect x="3" y="4" width="18" height="6" rx="2"/><rect x="3" y="14" width="18" height="6" rx="2"/>' +
    '<path d="M7 7h.01M7 17h.01M11 7h6M11 17h6"/></svg>'
);

// slug -> { state: 'ok' | 'error' | 'pending', at }; an unknown slug is
// probed once. Nothing is ever evicted: re-probing an evicted slug settles,
// schedules a refresh and evicts another one, which never converges. Past the
// cap an unknown slug simply counts as 'error' without a request. A failed
// probe may run again once ICON_RETRY_MS has passed, so a brief CDN outage
// does not leave generic icons until a reload; at most once per window, and
// only when a refresh walks that slug again.
const iconState = new Map();
const ICON_STATE_LIMIT = 4096;
const ICON_RETRY_MS = 10 * 60 * 1000;

function probeIcon(slug) {
    const entry = iconState.get(slug);
    if (entry && !(entry.state === 'error' && Date.now() - entry.at >= ICON_RETRY_MS)) {
        return entry.state;
    }
    if (!entry && iconState.size >= ICON_STATE_LIMIT) return 'error';
    iconState.set(slug, { state: 'pending', at: Date.now() });
    const probe = new Image();
    probe.addEventListener('load', () => {
        iconState.set(slug, { state: 'ok', at: Date.now() });
        scheduleIconRefresh();
    });
    probe.addEventListener('error', () => {
        iconState.set(slug, { state: 'error', at: Date.now() });
        scheduleIconRefresh();
    });
    probe.src = `${ICON_CDN}/${slug}.png`;
    return 'pending';
}

// Images referenced only by an ID (a digest or a bare container id) have no
// image path to look up, so only the container name is matched.
const BARE_IMAGE_ID = /^sha256:[0-9a-f]+$|^[0-9a-f]{12,64}$/;

function isBareImageId(image) {
    return BARE_IMAGE_ID.test(str(image).trim().toLowerCase());
}

// Every candidate must pass this before it can reach the CDN URL, so a name
// from an image reference cannot smuggle anything else into the request.
const ICON_SLUG = /^[a-z0-9-]{1,64}$/;
const ICON_CANDIDATE_LIMIT = 10;

// The container's icon may be our own logo instead of a CDN icon. "@self" is a
// sentinel candidate that resolves to the same favicon the header uses; it
// fails ICON_SLUG, so only the homelab-mapper alias can produce it, never a
// word of a name.
const SELF_ICON_SLUG = '@self';
const SELF_ICON_SRC = 'favicon.svg';

// Words that either exist in the CDN (git, code, box) and would be wrong
// icons, or would just waste a probe on a generic name.
const ICON_STOP_WORDS = new Set([
    'git', 'code', 'box', 'app', 'web', 'server', 'api', 'worker', 'db', 'dev',
    'test', 'prod', 'home', 'latest', 'official', 'io', 'the', 'docker',
    // "edge" is Microsoft Edge in the CDN, not an edge proxy.
    'edge'
]);

// Namespaces that say nothing about the software; the image name does.
const ICON_NAMESPACE_SKIP = new Set(['library', 'linuxserver', 'bitnami']);

// Aliases for images whose own words have no CDN icon. They are matched
// against the image's last segment, its namespace and the container name.
const ICON_ALIASES = new Map([
    ['pgvector', 'postgres'],
    ['postgis', 'postgres'],
    ['timescaledb', 'postgres'],
    ['certbot', 'lets-encrypt'],
    ['homelab-mapper', SELF_ICON_SLUG]
]);

// Split a name into the words a hyphen/underscore/dot separates.
function iconWords(value) {
    return str(value).toLowerCase().split(/[-_.]+/).filter(Boolean);
}

function isRegistrySegment(segment) {
    return segment.includes('.') || segment.includes(':') || segment === 'localhost';
}

// Whole word match: "homelab-mapper" is a word of "homelab-mapper-agent" (or
// "homelab_mapper.agent"), but not of "mapper".
function segmentHasAlias(segment, alias) {
    const value = str(segment).toLowerCase().replace(/[_.]+/g, '-');
    return value === alias || value.startsWith(alias + '-') || value.endsWith('-' + alias) ||
        value.includes('-' + alias + '-');
}

/**
 * Split an image reference into path segments with the digest and tag gone.
 * Returns [] for a bare image id, which has no image path at all.
 */
function imageSegments(image) {
    let raw = str(image).trim().toLowerCase();
    if (!raw || isBareImageId(raw)) return [];
    const at = raw.indexOf('@');
    if (at !== -1) raw = raw.slice(0, at);
    const segments = raw.split('/').filter(Boolean);
    if (segments.length === 0) return [];
    const last = segments.length - 1;
    const colon = segments[last].lastIndexOf(':');
    if (colon !== -1) segments[last] = segments[last].slice(0, colon);
    return segments.filter(Boolean);
}

// The container name as used for icon matching: leading slash and the
// compose replica index dropped, lower-cased, underscores as hyphens.
function iconContainerName(container) {
    let raw = container && container.names;
    if (Array.isArray(raw)) raw = raw[0];
    return str(raw).trim().replace(/^\/+/, '').toLowerCase().replace(/_/g, '-').replace(/-\d+$/, '');
}

/**
 * Ordered, deduplicated icon candidates for a container: alias hits, then the
 * image name (whole, then word by word), then the container name, and finally
 * the image's namespace. Whole names come first so multi-word icons such as
 * "uptime-kuma" win over their first word.
 */
function iconCandidates(container) {
    const segments = imageSegments(container && container.image);
    const lastIndex = segments.length - 1;
    const last = lastIndex >= 0 ? segments[lastIndex] : '';
    const namespaces = segments.slice(0, lastIndex).filter(segment => !isRegistrySegment(segment));
    const name = iconContainerName(container);

    const list = [];
    const seen = new Set();
    const add = (slug, isAlias = false) => {
        if (list.length >= ICON_CANDIDATE_LIMIT) return;
        const value = str(slug).toLowerCase();
        if (seen.has(value)) return;
        if (!(isAlias && value === SELF_ICON_SLUG)) {
            if (!ICON_SLUG.test(value) || ICON_STOP_WORDS.has(value) || /^\d+$/.test(value)) return;
        }
        seen.add(value);
        list.push(value);
    };
    const addWords = (value) => {
        for (const word of iconWords(value)) add(word);
    };

    for (const [alias, slug] of ICON_ALIASES) {
        if (!segmentHasAlias(last, alias) && !segmentHasAlias(name, alias) &&
            !namespaces.some(segment => segmentHasAlias(segment, alias))) continue;
        add(slug, true);
    }

    if (last) {
        add(last);
        addWords(last);
    }
    if (name) {
        add(name);
        addWords(name);
    }
    // Namespaces last: "immich-app/immich-server" already hits on the image
    // name, while "forgejo/runner" only finds forgejo here.
    for (let i = namespaces.length - 1; i >= 0; i--) {
        const segment = namespaces[i];
        if (ICON_NAMESPACE_SKIP.has(segment)) continue;
        add(segment);
        addWords(segment);
    }
    return list;
}

// image + container name -> { src, retryAt }. Only a settled outcome is
// cached, so a pending probe is walked again once it settles. An outcome that
// rests on a failed probe expires with that failure's retry window, so the
// next refresh after it re-walks the candidates. Past the limit nothing new
// is cached and the walk just runs each time, against probe states only.
const iconCache = new Map();
const ICON_CACHE_LIMIT = 4096;

/**
 * Resolve the icon for a container by walking its candidates in order: the
 * first slug known to exist wins, the current pending one keeps the generic
 * icon for now, and a failed slug moves on to the next candidate.
 */
function getAppIcon(container) {
    const key = str(container && container.image) + '\n' + iconContainerName(container);
    const cached = iconCache.get(key);
    if (cached !== undefined) {
        if (!cached.retryAt || Date.now() < cached.retryAt) return cached.src;
        iconCache.delete(key);
    }

    let src = CONTAINER_ICON;
    let settled = true;
    let retryAt = 0;
    for (const slug of iconCandidates(container)) {
        if (slug === SELF_ICON_SLUG) {
            src = SELF_ICON_SRC;
            break;
        }
        const state = probeIcon(slug);
        if (state === 'ok') {
            src = `${ICON_CDN}/${slug}.png`;
            break;
        }
        if (state === 'pending') {
            settled = false;
            break;
        }
        // 'error': this candidate has no icon, try the next one. A slug
        // refused by the cap has no entry and never retries.
        const failed = iconState.get(slug);
        if (failed) {
            const at = failed.at + ICON_RETRY_MS;
            if (!retryAt || at < retryAt) retryAt = at;
        }
    }
    if (settled && iconCache.size < ICON_CACHE_LIMIT) {
        iconCache.set(key, { src, retryAt });
    }
    return src;
}

// Probes settle one by one, often dozens on the first load; walking every
// tile once per frame instead of once per probe keeps that linear.
let iconRefreshFrame = 0;

function scheduleIconRefresh() {
    if (iconRefreshFrame) return;
    iconRefreshFrame = requestAnimationFrame(() => {
        iconRefreshFrame = 0;
        refreshContainerIcons();
    });
}

/**
 * A probe that settles can turn a fallback into a hit. Re-resolve every tile
 * and the inspector header in place so the late hit replaces the generic icon
 * without rebuilding anything.
 */
function refreshContainerIcons() {
    for (const cards of [gridCards, diagramCards]) {
        for (const entry of cards.values()) {
            for (const tile of entry.tiles.values()) {
                if (!tile.container) continue;
                const src = getAppIcon(tile.container);
                if (tile.iconSrc === src) continue;
                tile.iconSrc = src;
                setImgSrc(tile.img, src);
            }
        }
    }
    if (openDetail && detailRefs && detailRefs.iconContainer) {
        setDetailIcon(detailRefs, detailRefs.iconContainer);
    }
}

// Like the tiles, the inspector header remembers the src it asked for, so a
// URL that failed to load (and fell back to the generic icon) is not
// requested again on every poll.
function setDetailIcon(refs, container) {
    refs.iconContainer = container;
    const src = getAppIcon(container);
    if (refs.iconSrc === src) return;
    refs.iconSrc = src;
    setImgSrc(refs.iconImg, src);
}

// Host platform icon rules. Proxmox and Synology are detected from the host
// name/hostname first (their OS is usually Debian), then the distro is read
// from the reported OS/platform strings.
const HOST_ICON_RULES = [
    [/proxmox/, 'proxmox'],
    [/synology|diskstation|dsm/, 'synology'],
    [/raspberr|raspbian/, 'raspberry-pi'],
    [/ubuntu/, 'ubuntu-linux'],
    [/debian/, 'debian-linux'],
    [/fedora/, 'fedora'],
    [/alpine/, 'alpine'],
    // gopsutil reports the platform as "arch", not "archlinux"; the identity
    // tested here is os + ' ' + platform (e.g. "linux arch").
    [/\barch\b|arch ?linux|archlinux/, 'arch-linux'],
    [/centos/, 'centos'],
    [/rocky/, 'rocky-linux']
];

function hostIconSlug(host) {
    const identity = (str(host.name) + ' ' + str(host.hostname)).toLowerCase();
    if (/proxmox/.test(identity)) return 'proxmox';
    if (/synology|diskstation|dsm/.test(identity)) return 'synology';
    const system = (str(host.os) + ' ' + str(host.platform)).toLowerCase();
    for (const [re, slug] of HOST_ICON_RULES) {
        if (re.test(system)) return slug;
    }
    return '';
}

function hostIconUrl(host) {
    const slug = hostIconSlug(host);
    return slug ? `${ICON_CDN}/${slug}.png` : GENERIC_SERVER_ICON;
}

function setImgSrc(img, src) {
    if (img.getAttribute('src') !== src) {
        img.dataset.fallback = '';
        img.src = src;
    }
}

// --- Host / container status ---------------------------------------------

const HOST_STATUS = Object.freeze({
    online: { text: 'Online', chip: 'online' },
    offline: { text: 'Offline', chip: 'offline' },
    cert_mismatch: { text: 'Cert changed', chip: 'warn' },
    unauthorized: { text: 'Unauthorized', chip: 'warn' }
});

// The agent's IP address or hostname, without scheme or port.
function agentAddress(url) {
    try {
        return new URL(str(url).trim()).hostname;
    } catch {
        return '';
    }
}

function hostStatusKey(host) {
    const key = host && typeof host.status === 'string' ? host.status : '';
    return Object.prototype.hasOwnProperty.call(HOST_STATUS, key) ? key : 'offline';
}

function hostStatus(host) {
    return HOST_STATUS[hostStatusKey(host)];
}

function containersOf(host) {
    return Array.isArray(host && host.containers) ? host.containers.filter(isRecord) : [];
}

function findHostById(id) {
    const wanted = num(id);
    for (const host of lastHostsData) {
        if (isRecord(host) && num(host.id) === wanted) return host;
    }
    return null;
}

function findContainerByKey(host, key) {
    for (const container of containersOf(host)) {
        if (containerKey(container) === str(key)) return container;
    }
    return null;
}

function diskPercent(host) {
    const total = num(host.disk_total);
    return total > 0 ? (num(host.disk_used) / total) * 100 : 0;
}

// --- Filtering ------------------------------------------------------------

function normalizedQuery() {
    return filterQuery.trim().toLowerCase();
}

function textMatches(value, query) {
    return str(value).toLowerCase().indexOf(query) !== -1;
}

function hostSelfMatches(host, query) {
    return [
        host.name,
        host.hostname,
        host.os,
        host.platform,
        host.arch
    ].some(value => textMatches(value, query));
}

function containerMatches(container, query) {
    return textMatches(containerName(container), query) ||
        textMatches(container.image, query) ||
        textMatches(container.ports, query);
}

function filterInfoForHost(host, query) {
    if (!query) return { visible: true, containerKeys: null };
    if (hostSelfMatches(host, query)) return { visible: true, containerKeys: null };
    // An offline host has no live containers worth matching, and stopped
    // containers hidden by the toggle must not pull their host into the results.
    if (hostStatusKey(host) === 'offline') return { visible: false, containerKeys: null };
    const keys = new Set();
    for (const container of containersOf(host)) {
        if (!showStopped && isStoppedContainer(container)) continue;
        if (containerMatches(container, query)) keys.add(containerKey(container));
    }
    if (keys.size === 0) return { visible: false, containerKeys: null };
    return { visible: true, containerKeys: keys };
}

function countStopped(hosts) {
    let count = 0;
    for (const host of hosts) {
        for (const container of containersOf(host)) {
            if (isStoppedContainer(container)) count += 1;
        }
    }
    return count;
}

// --- Toasts / session handling -------------------------------------------

class SessionExpiredError extends Error {}

function showToast(message) {
    let container = document.getElementById('toast-container');
    if (!container) {
        container = el('div', { id: 'toast-container', className: 'toast-container' });
        document.body.appendChild(container);
    }
    for (const child of container.children) {
        if (child.textContent === message) return;
    }
    const toast = el('div', { className: 'toast', role: 'alert', text: message });
    container.appendChild(toast);
    setTimeout(() => toast.remove(), 7000);
}

function showSessionNotice() {
    if (document.getElementById('session-notice')) return;
    const reloadBtn = el('button', {
        className: 'btn primary-btn session-reload',
        type: 'button',
        text: 'Reload'
    });
    reloadBtn.addEventListener('click', () => window.location.reload());
    const notice = el('div', { id: 'session-notice', className: 'session-notice', role: 'alert' }, [
        el('span', { text: 'Session expired. Reload the page to sign in again.' }),
        reloadBtn
    ]);
    document.body.appendChild(notice);
}

function handleSessionExpired() {
    if (sessionExpired) return;
    sessionExpired = true;
    if (pollTimer !== null) {
        clearInterval(pollTimer);
        pollTimer = null;
    }
    showSessionNotice();
}

async function apiFetch(url, options) {
    const res = await fetch(url, options);
    if (res.status === 401) {
        handleSessionExpired();
        throw new SessionExpiredError('Session expired');
    }
    return res;
}

async function responseError(res) {
    try {
        const text = (await res.text()).trim();
        if (text && text.length <= 300) return text;
    } catch (e) {
        // fall through to the generic message
    }
    return `Request failed (HTTP ${res.status})`;
}

// --- Host card: shared pieces ---------------------------------------------

function setBarWidth(fill, percent) {
    fill.style.width = clamp(num(percent), 0, 100).toFixed(1) + '%';
}

function telemetryItem(label) {
    const unit = el('span');
    const value = el('div', { className: 'telemetry-val' });
    const fill = el('div', { className: 'bar-fill' });
    const top = el('div', { className: 'telemetry-top' }, [
        el('span', { className: 'telemetry-label' }, [label, unit]),
        value
    ]);
    const track = el('div', { className: 'bar-track' }, [fill]);
    return {
        el: el('div', { className: 'telemetry-item' }, [top, track]),
        unit,
        value,
        fill
    };
}

function createTelemetry(refs) {
    const cpu = telemetryItem('CPU');
    const ram = telemetryItem('RAM');
    const disk = telemetryItem('DISK');
    cpu.fill.className = 'bar-fill bar-cpu';
    ram.fill.className = 'bar-fill bar-ram';
    disk.fill.className = 'bar-fill bar-disk';
    refs.cpu = cpu;
    refs.ram = ram;
    refs.disk = disk;
    refs.telemetry = el('div', { className: 'telemetry-strip' }, [cpu.el, ram.el, disk.el]);
}

function hostMetaParts(host) {
    const parts = [];
    const hostname = str(host.hostname).trim();
    if (hostname) parts.push({ key: 'hostname', text: hostname, mono: true });
    const osName = hostOsName(host);
    if (osName) parts.push({ key: 'os', text: osName });
    const arch = str(host.arch).trim();
    if (arch) parts.push({ key: 'arch', text: arch, mono: true });
    const uptime = num(host.uptime);
    if (uptime > 0) parts.push({ key: 'uptime', text: 'up ' + formatUptime(uptime) });
    return parts;
}

// meta element -> { part key: span }, so a poll that only changes the uptime
// text updates that span instead of rebuilding the whole line.
const hostMetaSpans = new WeakMap();

function updateHostMeta(metaEl, host) {
    const parts = hostMetaParts(host);
    const signature = parts.map(part => part.key).join('|');
    if (metaEl.dataset.signature !== signature) {
        metaEl.dataset.signature = signature;
        const spans = {};
        const nodes = [];
        parts.forEach((part, index) => {
            if (index > 0) nodes.push(el('span', { className: 'dot-sep', text: '\u00b7' }));
            const span = el('span', { className: part.mono ? 'mono' : 'host-meta-text' });
            spans[part.key] = span;
            nodes.push(span);
        });
        metaEl.replaceChildren(...nodes);
        hostMetaSpans.set(metaEl, spans);
    }
    const spans = hostMetaSpans.get(metaEl);
    if (!spans) return;
    for (const part of parts) setText(spans[part.key], part.text);
}

/**
 * A colon-separated fingerprint as fixed lines of `perLine` byte pairs, so
 * the pinned and presented values break at the same place and line up pair
 * for pair. The lines are unbreakable inline spans with a <wbr> after each,
 * inside a parent exactly one line wide (.fp-wrap, in ch), so they wrap only
 * at the <wbr>s. Each line keeps its trailing colon and nothing between them
 * is a newline, so textContent (and a copied selection) is the unchanged
 * fingerprint on one line.
 */
function fingerprintLineNodes(fingerprint, perLine) {
    const parts = fingerprint.split(':');
    const nodes = [];
    for (let i = 0; i < parts.length; i += perLine) {
        const chunk = parts.slice(i, i + perLine).join(':');
        const more = i + perLine < parts.length;
        nodes.push(el('span', { className: 'fp-line', text: more ? chunk + ':' : chunk }));
        if (more) nodes.push(el('wbr'));
    }
    return nodes;
}

function updateCertRows(container, rows) {
    const signature = rows.map(row => row.k + '\u0000' + row.v).join('\u0001');
    if (container.dataset.signature === signature) return;
    container.dataset.signature = signature;
    const nodes = [];
    for (const row of rows) {
        const valueNode = row.v
            ? el('span', {
                className: 'cert-diff-v fp-wrap' + (row.className ? ' ' + row.className : ''),
                title: row.title || row.v
            }, fingerprintLineNodes(row.v, 8))
            : el('span', { className: 'cert-diff-v muted', text: row.empty || '—' });
        nodes.push(el('div', { className: 'cert-diff-row' }, [
            el('span', { className: 'cert-diff-k', text: row.k }),
            valueNode
        ]));
    }
    container.replaceChildren(...nodes);
}

function containerCountNodes(containers) {
    let running = 0;
    let stopped = 0;
    let restarting = 0;
    let dead = 0;
    for (const container of containers) {
        const state = str(container.state).toLowerCase();
        if (state === 'running') running += 1;
        else if (state === 'restarting') restarting += 1;
        else if (state === 'dead') dead += 1;
        // Matches isStoppedContainer (exited, created, paused): the same
        // containers the "Show stopped" toggle hides.
        else if (isStoppedContainer(container)) stopped += 1;
    }
    const nodes = [document.createTextNode(`${running} running`)];
    if (stopped > 0) nodes.push(document.createTextNode(` \u00b7 ${stopped} stopped`));
    if (restarting > 0) {
        nodes.push(document.createTextNode(' \u00b7 '));
        nodes.push(el('span', { className: 'alert-txt', text: `${restarting} restarting` }));
    }
    if (dead > 0) {
        nodes.push(document.createTextNode(' \u00b7 '));
        nodes.push(el('span', { className: 'alert-txt', text: `${dead} dead` }));
    }
    return { nodes, signature: `${running}/${stopped}/${restarting}/${dead}` };
}

// --- Host card: container tiles -------------------------------------------

function createContainerTile(host, container) {
    const img = el('img', { alt: '', decoding: 'async' });
    img.addEventListener('error', () => {
        if (img.dataset.fallback === '1') return;
        img.dataset.fallback = '1';
        img.src = CONTAINER_ICON;
    });
    img.addEventListener('load', scheduleDiagramDraw);
    const dot = el('span', { className: 'c-status-dot' });
    const iconWrap = el('div', { className: 'c-icon-wrap' }, [img, dot]);
    const name = el('div', { className: 'c-name' });
    const sub = el('div', { className: 'c-sub' });
    const tile = el('button', {
        className: 'c-tile',
        type: 'button',
        dataset: {
            hostId: String(num(host.id)),
            containerKey: containerKey(container)
        }
    }, [
        iconWrap,
        el('div', { className: 'c-body' }, [name, sub])
    ]);
    return { el: tile, img, dot, name, sub, container, iconSrc: '' };
}

function updateContainerTile(tileEntry, container) {
    const state = str(container.state).toLowerCase();
    const cls = stateClass(state);
    const name = containerName(container);
    const sub = containerSub(container);

    const wantedClass = `c-tile state-${cls}`;
    if (tileEntry.el.className !== wantedClass) tileEntry.el.className = wantedClass;
    setText(tileEntry.name, name);
    setText(tileEntry.sub, sub);
    const title = name;
    if (tileEntry.el.title !== title) tileEntry.el.title = title;
    const aria = `Open ${name} details`;
    if (tileEntry.el.getAttribute('aria-label') !== aria) tileEntry.el.setAttribute('aria-label', aria);
    const dotClassName = `c-status-dot ${dotClass(state)}`;
    if (tileEntry.dot.className !== dotClassName) tileEntry.dot.className = dotClassName;

    const src = getAppIcon(container);
    tileEntry.container = container;
    if (tileEntry.iconSrc !== src) {
        tileEntry.iconSrc = src;
        setImgSrc(tileEntry.img, src);
    }
}

// --- Host card: build / update --------------------------------------------

function createHostCard(host, variant) {
    const refs = {};
    const card = el('article', {
        className: 'host-node ' + (variant === 'diagram' ? 'in-diagram' : 'in-grid'),
        dataset: { hostId: String(num(host.id)) }
    });

    if (variant === 'diagram') {
        refs.port = el('span', { className: 'host-port' });
        card.appendChild(refs.port);
    }

    refs.iconImg = el('img', { alt: '', decoding: 'async' });
    refs.iconImg.addEventListener('error', () => {
        refs.iconImg.src = GENERIC_SERVER_ICON;
    });
    refs.iconImg.addEventListener('load', scheduleDiagramDraw);
    const iconBox = el('div', { className: 'host-os-badge' }, [refs.iconImg]);

    refs.name = el('span', { className: 'host-name' });
    refs.meta = el('div', { className: 'host-meta-line' });
    refs.nameLine = el('div', { className: 'host-name-line' }, [refs.name]);
    // Grid cards show the full agent URL next to the name; diagram cards only
    // its IP address or hostname.
    refs.address = el('span', { className: 'host-address' });
    refs.nameLine.appendChild(refs.address);
    const titleBlock = el('div', { className: 'host-title-block' }, [refs.nameLine, refs.meta]);
    const identity = el('div', { className: 'host-identity' }, [iconBox, titleBlock]);

    refs.statusLabel = el('span');
    refs.statusChip = el('span', { className: 'status-chip' }, [
        el('span', { className: 's-dot' }),
        refs.statusLabel
    ]);

    refs.tlsText = el('span', { className: 'tls-text' });
    refs.tls = el('button', {
        className: 'tls-tag',
        type: 'button',
        dataset: { action: 'show-fingerprint', hostId: String(num(host.id)) }
    }, [lockIcon(), refs.tlsText]);

    refs.menuBtn = el('button', {
        className: 'icon-btn host-menu-btn',
        type: 'button',
        title: 'Host actions',
        'aria-label': 'Host actions',
        'aria-haspopup': 'true',
        'aria-expanded': 'false',
        text: '\u22ef'
    });
    refs.menu = el('div', { className: 'host-menu hidden' }, [
        el('button', {
            className: 'host-menu-item',
            type: 'button',
            text: 'Show fingerprint',
            dataset: { action: 'show-fingerprint', hostId: String(num(host.id)) }
        }),
        el('button', {
            className: 'host-menu-item danger',
            type: 'button',
            text: 'Remove host',
            dataset: { action: 'delete-host', hostId: String(num(host.id)) }
        })
    ]);
    const actions = el('div', { className: 'host-actions' }, [refs.menuBtn, refs.menu]);
    const badgesRow = el('div', { className: 'host-badges-row' }, [refs.tls, actions]);
    const right = el('div', { className: 'host-right' }, [refs.statusChip, badgesRow]);
    const header = el('div', { className: 'host-header' }, [identity, right]);

    refs.bannerLabel = el('span');
    refs.bannerTitle = el('div', { className: 'cert-alert-title' }, [warningIcon(), refs.bannerLabel]);
    refs.bannerRows = el('div', { className: 'cert-diff-rows' });
    const bannerInfo = [refs.bannerTitle, refs.bannerRows];
    if (variant === 'diagram') {
        // The diagram card has no extras block, so a warned host has nowhere
        // else to show its endpoint.
        refs.bannerUrl = el('div', { className: 'cert-alert-url' });
        bannerInfo.push(refs.bannerUrl);
    }
    refs.trustBtn = el('button', {
        className: 'btn-trust',
        type: 'button',
        text: 'Trust cert',
        dataset: { action: 'trust-host', hostId: String(num(host.id)) }
    });
    refs.banner = el('div', { className: 'cert-alert-box hidden' }, [
        el('div', { className: 'cert-alert-info' }, bannerInfo),
        refs.trustBtn
    ]);

    refs.offlineSeen = el('span', { className: 'offline-time' });
    refs.offlineUrl = el('div', { className: 'offline-kv-val' });
    refs.offline = el('div', { className: 'offline-panel hidden' }, [
        el('div', { className: 'offline-top' }, [
            el('div', { className: 'offline-msg' }, [
                powerIcon(),
                el('span', { text: 'Agent not responding' })
            ]),
            refs.offlineSeen
        ]),
        el('div', { className: 'offline-meta-grid' }, [
            el('div', {}, [
                el('div', { className: 'offline-kv-label', text: 'Agent endpoint' }),
                refs.offlineUrl
            ])
        ])
    ]);

    createTelemetry(refs);

    refs.staleTime = el('span');
    refs.staleVals = el('div', { className: 'stale-vals' });
    refs.stale = el('div', { className: 'stale-metrics-row hidden' }, [
        refs.staleTime,
        refs.staleVals
    ]);

    refs.sectionTitle = el('span', { className: 'section-title', text: 'Containers' });
    refs.sectionCount = el('span', { className: 'section-count' });
    refs.tiles = el('div', { className: 'containers-grid' });
    refs.empty = el('div', { className: 'app-empty hidden' });
    refs.section = el('div', { className: 'container-section' }, [
        el('div', { className: 'section-head' }, [refs.sectionTitle, refs.sectionCount]),
        refs.tiles,
        refs.empty
    ]);

    card.appendChild(header);
    card.appendChild(refs.banner);
    card.appendChild(refs.offline);
    // Diagram cards are the compact overview: their usage summary sits on the
    // name line instead of in a box of its own.
    if (variant === 'diagram') refs.nameLine.appendChild(refs.telemetry);
    else card.appendChild(refs.telemetry);
    card.appendChild(refs.stale);
    card.appendChild(refs.section);

    return {
        el: card,
        refs,
        variant,
        hostId: num(host.id),
        nameKey: '',
        statusKey: 'offline',
        side: 'left',
        visible: true,
        pin: null,
        tiles: new Map() // container key -> tile entry
    };
}

function updateTelemetry(refs, host) {
    const cpu = num(host.cpu_usage);
    const cores = num(host.cpu_cores);
    const mem = num(host.mem_percent);
    const memTotal = num(host.mem_total);
    const disk = diskPercent(host);
    const diskTotal = num(host.disk_total);

    setText(refs.cpu.unit, cores > 0 ? `${cores}c` : '');
    setText(refs.cpu.value, formatPercent(cpu));
    setBarWidth(refs.cpu.fill, cpu);

    setText(refs.ram.unit, memTotal > 0 ? formatBytesCompact(memTotal) : '');
    setText(refs.ram.value, formatPercent(mem));
    setBarWidth(refs.ram.fill, mem);

    setText(refs.disk.unit, diskTotal > 0 ? formatBytesCompact(diskTotal) : '');
    setText(refs.disk.value, formatPercent(disk));
    setBarWidth(refs.disk.fill, disk);
    const high = disk >= 70;
    const diskClass = 'telemetry-val' + (high ? ' high' : '');
    if (refs.disk.value.className !== diskClass) refs.disk.value.className = diskClass;
    const diskFillClass = 'bar-fill ' + (high ? 'bar-disk-high' : 'bar-disk');
    if (refs.disk.fill.className !== diskFillClass) refs.disk.fill.className = diskFillClass;
}

function updateHostBanner(entry, host, statusKey) {
    const refs = entry.refs;
    const show = statusKey === 'cert_mismatch' || statusKey === 'unauthorized';
    refs.banner.classList.toggle('hidden', !show);
    if (!show) return;

    if (refs.bannerUrl) setText(refs.bannerUrl, 'Agent ' + (str(host.url).trim() || '—'));

    if (statusKey === 'cert_mismatch') {
        setText(refs.bannerLabel, 'Agent presented a new TLS certificate');
        const pinned = str(host.cert_fingerprint).trim();
        const pending = str(host.pending_fingerprint).trim();
        updateCertRows(refs.bannerRows, [
            { k: 'Pinned', v: pinned, empty: 'Not pinned yet' },
            { k: 'Presented', v: pending, empty: 'Not received yet', className: 'new' }
        ]);
        refs.trustBtn.classList.remove('hidden');
        refs.trustBtn.disabled = !pending || trustInFlight.has(num(host.id));
        refs.trustBtn.title = pending
            ? 'Trust the certificate the agent is presenting'
            : 'Waiting for the agent to present its certificate';
    } else {
        setText(refs.bannerLabel, 'The agent rejected the API token');
        updateCertRows(refs.bannerRows, []);
        refs.trustBtn.classList.add('hidden');
    }
}

function updateOfflinePanel(entry, host) {
    const refs = entry.refs;
    setText(refs.offlineSeen, 'Last seen ' + relativeTime(host.last_seen));
    setText(refs.offlineUrl, str(host.url).trim() || '—');
}

function updateStaleMetrics(entry, host) {
    const refs = entry.refs;
    setText(refs.staleTime, 'Last known \u00b7 ' + relativeTime(host.last_seen));
    const signature = `${num(host.cpu_usage)}|${num(host.mem_percent)}|${diskPercent(host).toFixed(2)}`;
    if (refs.staleVals.dataset.signature === signature) return;
    refs.staleVals.dataset.signature = signature;
    refs.staleVals.replaceChildren(
        el('span', { text: 'CPU ' + formatPercent(host.cpu_usage) }),
        el('span', { text: 'RAM ' + formatPercent(host.mem_percent) }),
        el('span', { text: 'DISK ' + formatPercent(diskPercent(host)) })
    );
}

function updateContainerSection(entry, host, statusKey, filterInfo) {
    const refs = entry.refs;
    const offline = statusKey === 'offline';
    refs.section.classList.toggle('hidden', offline);
    if (offline) return;

    setText(refs.sectionTitle, statusKey === 'online' ? 'Containers' : 'Last known containers');

    const containers = containersOf(host);
    const counts = containerCountNodes(containers);
    if (refs.sectionCount.dataset.signature !== counts.signature) {
        refs.sectionCount.dataset.signature = counts.signature;
        refs.sectionCount.replaceChildren(...counts.nodes);
    }

    const seen = new Set();
    const ordered = [];
    for (const container of containers) {
        const key = containerKey(container);
        seen.add(key);
        let tile = entry.tiles.get(key);
        if (!tile) {
            tile = createContainerTile(host, container);
            entry.tiles.set(key, tile);
        }
        updateContainerTile(tile, container);
        const hiddenByStopped = !showStopped && isStoppedContainer(container);
        const hiddenByFilter = filterInfo.containerKeys !== null &&
            !filterInfo.containerKeys.has(key);
        tile.el.classList.toggle('hidden', hiddenByStopped || hiddenByFilter);
        ordered.push(tile.el);
    }

    // Sparse is about what is actually on screen: hiding stopped tiles can
    // leave a big card with only a few visible ones, which look better in the
    // roomier two-column layout.
    const visibleTiles = ordered.filter(node => !node.classList.contains('hidden')).length;
    refs.tiles.classList.toggle('is-sparse', visibleTiles <= 8);

    for (const [key, tile] of Array.from(entry.tiles.entries())) {
        if (seen.has(key)) continue;
        tile.el.remove();
        entry.tiles.delete(key);
    }

    const current = Array.from(refs.tiles.children);
    const orderChanged = current.length !== ordered.length ||
        current.some((node, index) => node !== ordered[index]);
    if (orderChanged) refs.tiles.replaceChildren(...ordered);

    const anyVisible = ordered.some(node => !node.classList.contains('hidden'));
    if (containers.length === 0) {
        setText(refs.empty, 'No containers found.');
        refs.empty.classList.remove('hidden');
    } else if (!anyVisible) {
        setText(refs.empty, showStopped ? 'No matching containers.' : 'No running containers.');
        refs.empty.classList.remove('hidden');
    } else {
        refs.empty.classList.add('hidden');
    }
}

function updateHostCard(entry, host, filterInfo) {
    const refs = entry.refs;
    const statusKey = hostStatusKey(host);
    const status = HOST_STATUS[statusKey];
    entry.statusKey = statusKey;
    entry.nameKey = str(host.name).trim() || 'host ' + num(host.id);
    entry.visible = filterInfo.visible;

    entry.el.classList.toggle('hidden', !filterInfo.visible);
    entry.el.classList.toggle('host-warn', statusKey === 'cert_mismatch' || statusKey === 'unauthorized');
    entry.el.classList.toggle('host-offline', statusKey === 'offline');
    entry.el.dataset.status = statusKey;

    const iconUrl = hostIconUrl(host);
    if (entry.iconUrl !== iconUrl) {
        entry.iconUrl = iconUrl;
        setImgSrc(refs.iconImg, iconUrl);
    }
    refs.iconImg.alt = '';

    setText(refs.name, str(host.name).trim() || 'Unnamed host');
    updateHostMeta(refs.meta, host);

    const chipClass = `status-chip ${status.chip}`;
    if (refs.statusChip.className !== chipClass) refs.statusChip.className = chipClass;
    setText(refs.statusLabel, status.text);

    // The fingerprint itself only matters when deciding whether to trust a
    // new certificate (the cert-changed banner shows it then); here the badge
    // just says whether the agent's certificate matches the pinned one, and
    // opens the fingerprint dialog. "Verified" is the plain-language label
    // for a pinned certificate the agent is still presenting.
    const fingerprint = str(host.cert_fingerprint).trim();
    // A pending fingerprint means the agent is presenting another
    // certificate, whatever the status says.
    const pendingFingerprint = str(host.pending_fingerprint).trim();
    const certChanged = statusKey === 'cert_mismatch' || Boolean(pendingFingerprint);
    const verified = Boolean(fingerprint) && !certChanged;
    setText(refs.tlsText, verified ? 'Verified' : 'Unverified');
    let tlsTitle = 'Certificate verified. Show its fingerprint';
    if (certChanged) tlsTitle = 'Certificate changed: the agent presented a different certificate. Show the pinned fingerprint';
    else if (!fingerprint) tlsTitle = 'Not verified yet: the certificate is pinned on the first successful poll';
    // The visible text is only "Verified"/"Unverified"; the accessible name
    // carries the whole explanation, as the tooltip does.
    if (refs.tls.title !== tlsTitle) {
        refs.tls.title = tlsTitle;
        refs.tls.setAttribute('aria-label', tlsTitle);
    }
    refs.tls.classList.toggle('is-muted', !fingerprint);

    updateHostBanner(entry, host, statusKey);

    const offline = statusKey === 'offline';
    refs.offline.classList.toggle('hidden', !offline);
    if (offline) updateOfflinePanel(entry, host);

    const online = statusKey === 'online';
    refs.telemetry.classList.toggle('hidden', !online);
    if (online) updateTelemetry(refs, host);

    const stale = statusKey === 'cert_mismatch' || statusKey === 'unauthorized';
    refs.stale.classList.toggle('hidden', !stale);
    if (stale) updateStaleMetrics(entry, host);

    const address = entry.variant === 'diagram' ? agentAddress(host.url) : str(host.url).trim();
    setText(refs.address, address);
    refs.address.title = str(host.url).trim();
    refs.address.classList.toggle('hidden', !address);

    updateContainerSection(entry, host, statusKey, filterInfo);
}

function updateCardSet(map, list, variant) {
    const seen = new Set();
    const query = normalizedQuery();
    for (const host of list) {
        const id = num(host.id);
        seen.add(id);
        let entry = map.get(id);
        if (!entry) {
            entry = createHostCard(host, variant);
            map.set(id, entry);
            if (variant === 'diagram') wingLeft.appendChild(entry.el);
        }
        const filterInfo = filterInfoForHost(host, query);
        updateHostCard(entry, host, filterInfo);
    }
    for (const [id, entry] of Array.from(map.entries())) {
        if (seen.has(id)) continue;
        entry.el.remove();
        map.delete(id);
    }
}

// --- Grid view ------------------------------------------------------------

function setGridEmpty(message) {
    if (!message) {
        if (gridEmptyEl) {
            gridEmptyEl.remove();
            gridEmptyEl = null;
        }
        return;
    }
    if (!gridEmptyEl) gridEmptyEl = el('div', { className: 'empty-state' });
    setText(gridEmptyEl, message);
    if (!gridEmptyEl.isConnected) hostsGrid.appendChild(gridEmptyEl);
}

function renderHosts(hosts) {
    const list = Array.isArray(hosts) ? hosts.filter(isRecord) : [];
    renderLoadState();
    if (hostsLoadState !== 'ready') return;
    setGridEmpty(null);

    if (list.length === 0) {
        for (const entry of gridCards.values()) entry.el.remove();
        gridCards.clear();
        setGridEmpty('No hosts added yet. Click "Add Host" to start monitoring your homelab!');
        updateDetailDialog();
        return;
    }

    updateCardSet(gridCards, list, 'grid');

    list.forEach((host, index) => {
        const entry = gridCards.get(num(host.id));
        const current = hostsGrid.children[index];
        if (current !== entry.el) hostsGrid.insertBefore(entry.el, current || null);
    });

    const anyVisible = list.some(host => {
        const entry = gridCards.get(num(host.id));
        return entry && entry.visible;
    });
    setGridEmpty(anyVisible ? null : 'No hosts match the filter.');
    updateDetailDialog();
}

// --- Diagram view ---------------------------------------------------------

function compareCardEntries(a, b) {
    const byName = a.nameKey.localeCompare(b.nameKey, undefined, { sensitivity: 'base' });
    return byName !== 0 ? byName : a.hostId - b.hostId;
}

function setCardSide(entry, side, wide) {
    entry.el.classList.toggle('port-right', wide && side === 'left');
    entry.el.classList.toggle('port-left', !wide || side === 'right');
}

function setDiagramEmpty(message) {
    if (!message) {
        if (diagramEmptyEl) {
            diagramEmptyEl.remove();
            diagramEmptyEl = null;
        }
        return;
    }
    if (!diagramEmptyEl) diagramEmptyEl = el('div', { className: 'empty-state' });
    setText(diagramEmptyEl, message);
    if (!diagramEmptyEl.isConnected) topologyWings.appendChild(diagramEmptyEl);
}

function updateManifold(entries, narrow) {
    for (const entry of entries) entry.pin = null;
    hubManifold.replaceChildren();
    const show = !narrow && entries.length > 0;
    hubManifold.classList.toggle('hidden', !show);
    if (!show) return;

    // Per group: its left wing top to bottom, then its right wing bottom to
    // top, so every wire peels off its trunk without crossing another.
    const pinOrder = [];
    for (let column = 0; column < wingColumns.length; column += 2) {
        const left = entries.filter(entry => entry.column === column);
        const right = entries.filter(entry => entry.column === column + 1).reverse();
        pinOrder.push(...left, ...right);
    }
    hubManifold.style.width = clamp(pinOrder.length * 12 + 10, 58, 96) + 'px';
    pinOrder.forEach((entry, index) => {
        entry.pinIndex = index;
        const pinClass = entry.statusKey === 'online' ? 'manifold-pin' :
            'manifold-pin ' + (entry.statusKey === 'offline' ? 'offline' : 'warn');
        const pin = el('span', { className: pinClass });
        hubManifold.appendChild(pin);
        entry.pin = pin;
    });
}

/**
 * Place cards in a wing in the given order, moving only the nodes that are
 * actually out of place. Re-appending cards on every poll would detach them
 * from the document (and could clear a text selection inside a fingerprint).
 */
function orderWing(wing, entries) {
    const desired = entries.map(entry => entry.el);
    const visible = Array.from(wing.children).filter(child =>
        child.classList.contains('host-node') && !child.classList.contains('hidden'));
    const alreadyOrdered = visible.length === desired.length &&
        visible.every((node, index) => node === desired[index]) &&
        desired.every(node => node.parentNode === wing);
    if (alreadyOrdered) return;

    let reference = null;
    for (let index = desired.length - 1; index >= 0; index -= 1) {
        const node = desired[index];
        if (node.parentNode !== wing || node.nextElementSibling !== reference) {
            wing.insertBefore(node, reference);
        }
        reference = node;
    }
}

/**
 * One trunk group (two wing columns) for up to two hosts, two groups side by
 * side (four columns) from three on.
 */
function diagramColumnCount(count) {
    return count >= 3 ? 4 : 2;
}

/**
 * Tallest-first balanced split: each card goes to whichever column is
 * currently shortest (the leftmost on a tie), so tall cards do not pile up in
 * one column. Equal heights fall back to the normal name-then-id order. Three
 * hosts therefore fill the first group and the second group's left wing, and
 * four put one card in every column.
 *
 * A poll that only adds or removes hosts passes rebalance = false: the known
 * hosts keep their column (their heights are seeded first), only the new ids
 * are placed, tallest first, into the shortest column, and ids that are no
 * longer visible are dropped. That way a newly added host never moves
 * existing cards between columns.
 */
function assignDiagramWings(entries, rebalance, columns) {
    const ordered = entries.slice().sort((a, b) => {
        const byHeight = (b.el.offsetHeight || 0) - (a.el.offsetHeight || 0);
        return byHeight !== 0 ? byHeight : compareCardEntries(a, b);
    });
    const heights = new Array(columns).fill(0);
    const counts = new Array(columns).fill(0);
    const wings = new Map();

    if (!rebalance) {
        const byId = new Map(entries.map(entry => [entry.hostId, entry]));
        for (const [id, column] of diagramWings) {
            const entry = byId.get(id);
            if (!entry || column >= columns) continue; // no longer visible: drop it
            wings.set(id, column);
            heights[column] += (entry.el.offsetHeight || 0) + 20;
            counts[column] += 1;
        }

        // A removal can empty a column while another still holds several
        // cards, or (with no more cards than columns) leave a hole before the
        // last filled column. The set changed anyway, so a full tallest-first
        // split (which may move the remaining cards) is fine and looks better
        // than a gap. A single leftover card stays put.
        const lopsided = counts.includes(0) && counts.some(count => count >= 2);
        const holed = entries.length <= columns &&
            counts.some((count, index) => count === 0 && counts.slice(index + 1).some(Boolean));
        if (lopsided || holed) {
            wings.clear();
            heights.fill(0);
        }
    }

    for (const entry of ordered) {
        if (wings.has(entry.hostId)) continue;
        const column = heights.indexOf(Math.min(...heights));
        heights[column] += (entry.el.offsetHeight || 0) + 20;
        wings.set(entry.hostId, column);
    }
    return wings;
}

function sameWings(a, b) {
    if (a.size !== b.size) return false;
    for (const [id, side] of b) {
        if (a.get(id) !== side) return false;
    }
    return true;
}

function visibleDiagramEntries() {
    return Array.from(diagramCards.values())
        .filter(entry => !entry.el.classList.contains('hidden'))
        .sort(compareCardEntries);
}

function layoutDiagram() {
    if (currentView !== 'diagram' || diagramContainer.classList.contains('hidden')) return;
    const narrow = window.matchMedia('(max-width: 999px)').matches;
    diagramContainer.classList.toggle('layout-narrow', narrow);

    const entries = visibleDiagramEntries();
    const columns = narrow ? 1 : diagramColumnCount(entries.length);
    diagramContainer.classList.toggle('layout-quad', columns === 4);
    // Switching between one group and two moves every card, so a pan or zoom
    // made for the old layout can leave the canvas blank: frame it afresh.
    const quad = columns === 4;
    if (diagramLayoutQuad !== null && diagramLayoutQuad !== quad) resetDiagramFraming();
    diagramLayoutQuad = quad;

    const scope = (narrow ? 'narrow' : 'wide' + columns) + '\u0000' + normalizedQuery();
    const rebalance = diagramWingScope !== scope;
    diagramWingScope = scope;

    const signature = scope + '\u0000' + entries.map(entry => entry.hostId).join(',');
    if (diagramWingSignature !== signature) {
        diagramWingSignature = signature;
        if (narrow) {
            // One column: no wings to keep, and the next wide layout rebalances.
            diagramWings.clear();
        } else {
            diagramWings = assignDiagramWings(entries, rebalance, columns);
        }
    }

    if (narrow) {
        for (const entry of entries) {
            entry.column = 0;
            setCardSide(entry, 'left', false);
        }
        orderWing(wingLeft, entries);
    } else {
        const lists = wingColumns.map(() => []);
        for (const entry of entries) {
            const column = diagramWings.get(entry.hostId) || 0;
            entry.column = column;
            setCardSide(entry, column % 2 === 0 ? 'left' : 'right', true);
            lists[column].push(entry);
        }
        wingColumns.forEach((wing, index) => orderWing(wing, lists[index]));
    }

    // Two groups route their wires along a bus between the hub and the cards,
    // one row per wire of the fuller group; make room for it.
    let busPadding = '';
    if (columns === 4) {
        const wires = Math.max(...[0, 2].map(column =>
            entries.filter(entry => entry.column === column || entry.column === column + 1).length));
        const busHeight = DIAGRAM_BUS_OFFSET + (wires - 1) * DIAGRAM_BUS_STEP + DIAGRAM_BUS_OFFSET;
        busPadding = Math.max(0, busHeight - DIAGRAM_HUB_GAP) + 'px';
    }
    if (topologyWings.style.paddingTop !== busPadding) topologyWings.style.paddingTop = busPadding;

    updateManifold(entries, narrow);
    // A font batch that loaded before any cards were showing is applied on
    // the next layout that has them.
    if (diagramFontsPending) requestAnimationFrame(rebalanceWingsAfterFonts);
}

/**
 * Cards can be measured before the web fonts have loaded, and the real font
 * can make them taller or shorter. After each font batch loads, rebalance
 * once, but only when the cards would actually change wing. The pass waits
 * until the wide diagram is showing cards, and is skipped for good once the
 * user has panned or zoomed. It is deferred while text in the diagram is
 * selected, so moving a card never clears a selection.
 */
function rebalanceWingsAfterFonts() {
    if (!diagramFontsPending) return;
    if (diagramUserAdjusted) {
        diagramFontsPending = false;
        return;
    }
    if (currentView !== 'diagram' || diagramContainer.classList.contains('hidden')) return;
    if (window.matchMedia('(max-width: 999px)').matches) return;
    const entries = visibleDiagramEntries();
    if (entries.length === 0) return;
    const selection = window.getSelection();
    const selectionInDiagram = selection && !selection.isCollapsed &&
        (diagramContainer.contains(selection.anchorNode) || diagramContainer.contains(selection.focusNode));
    if (selectionInDiagram) return;

    diagramFontsPending = false;
    const next = assignDiagramWings(entries, true, diagramColumnCount(entries.length));
    if (sameWings(diagramWings, next)) return;
    diagramWings = next;
    scheduleDiagramFit();
}

function updateHub(hosts) {
    let onlineHosts = 0;
    let totalContainers = 0;
    let runningContainers = 0;
    let issues = 0;

    for (const host of hosts) {
        if (hostStatusKey(host) === 'online') onlineHosts += 1;
        else issues += 1;
        for (const container of containersOf(host)) {
            totalContainers += 1;
            const state = str(container.state).toLowerCase();
            if (state === 'running') runningContainers += 1;
            else if (state === 'restarting' || state === 'dead') issues += 1;
        }
    }

    setText(hubHostsOnline, `${onlineHosts}/${hosts.length}`);
    setText(hubContainersRunning, `${runningContainers}/${totalContainers}`);
    hubIssues.classList.toggle('hidden', issues === 0);
    if (issues > 0) setText(hubIssuesLabel, `${issues} issue${issues === 1 ? '' : 's'}`);
}

function renderDiagram(hosts) {
    const list = Array.isArray(hosts) ? hosts.filter(isRecord) : [];
    renderLoadState();
    if (hostsLoadState !== 'ready') {
        updateHub(list);
        scheduleDiagramDraw();
        return;
    }

    updateCardSet(diagramCards, list, 'diagram');

    if (list.length === 0) {
        setDiagramEmpty('No hosts added yet. Click "Add Host" to start monitoring your homelab!');
    } else {
        const anyVisible = list.some(host => {
            const entry = diagramCards.get(num(host.id));
            return entry && entry.visible;
        });
        setDiagramEmpty(anyVisible ? null : 'No hosts match the filter.');
    }

    updateHub(list);
    layoutDiagram();
    scheduleDiagramDraw();
    updateDetailDialog();
}

// --- Diagram connectors ---------------------------------------------------

function connectorClass(statusKey) {
    if (statusKey === 'online') return 'online';
    if (statusKey === 'offline') return 'offline';
    return 'warn';
}

function addConnectorMarker(svg, x, y, statusKey) {
    if (statusKey === 'online') return;
    const offline = statusKey === 'offline';
    const group = svgEl('g', {
        class: 'connector-marker ' + (offline ? 'offline' : 'warn'),
        transform: `translate(${x} ${y})`
    });
    group.appendChild(svgEl('circle', { r: '7', class: 'marker-circle' }));
    if (offline) {
        group.appendChild(svgEl('path', {
            d: 'M -2.4 -2.4 L 2.4 2.4 M 2.4 -2.4 L -2.4 2.4',
            class: 'marker-glyph'
        }));
    } else {
        group.appendChild(svgEl('path', { d: 'M 0 -3 L 0 0.7', class: 'marker-glyph' }));
        group.appendChild(svgEl('circle', { cx: '0', cy: '3', r: '0.85', fill: '#e3b341' }));
    }
    svg.appendChild(group);
}

function drawConnectors() {
    if (currentView !== 'diagram' || diagramContainer.classList.contains('hidden')) return;
    const width = diagramTransform.offsetWidth;
    const height = diagramTransform.offsetHeight;
    if (!width || !height) return;

    topologySvg.setAttribute('viewBox', `0 0 ${width} ${height}`);
    topologySvg.replaceChildren();

    const mobile = window.matchMedia('(max-width: 639px)').matches;
    if (mobile) return;
    const narrow = window.matchMedia('(max-width: 999px)').matches;

    const entries = Array.from(diagramCards.values())
        .filter(entry => !entry.el.classList.contains('hidden'))
        .sort(compareCardEntries);
    if (entries.length === 0) return;

    const layerRect = diagramTransform.getBoundingClientRect();
    if (layerRect.width <= 0) return;
    const scale = layerRect.width / width || 1;

    function point(node) {
        const rect = node.getBoundingClientRect();
        return {
            x: (rect.left + rect.width / 2 - layerRect.left) / scale,
            y: (rect.top + rect.height / 2 - layerRect.top) / scale
        };
    }

    if (narrow) {
        const wingsRect = topologyWings.getBoundingClientRect();
        const spineX = (wingsRect.left - layerRect.left) / scale + 24;
        const hubRect = serverHub.getBoundingClientRect();
        const hubCenterX = (hubRect.left + hubRect.width / 2 - layerRect.left) / scale;
        const hubBottomY = (hubRect.bottom - layerRect.top) / scale;
        const spineTop = hubBottomY + 16;

        topologySvg.appendChild(svgEl('path', {
            d: `M ${hubCenterX} ${hubBottomY} L ${hubCenterX} ${spineTop} L ${spineX} ${spineTop}`,
            class: 'connector online'
        }));

        let previousY = spineTop;
        for (const entry of entries) {
            if (!entry.refs.port) continue;
            const port = point(entry.refs.port);
            const y = port.y;
            const startY = Math.min(previousY, y);
            const dx = Math.max(0, port.x - spineX);
            const radius = Math.min(12, dx / 2, Math.max(0, (y - startY) / 2));
            const d = `M ${spineX} ${startY} L ${spineX} ${y - radius} ` +
                `Q ${spineX} ${y} ${spineX + radius} ${y} L ${port.x} ${y}`;
            topologySvg.appendChild(svgEl('path', {
                d,
                class: 'connector ' + connectorClass(entry.statusKey)
            }));
            addConnectorMarker(topologySvg, (spineX + port.x) / 2, y, entry.statusKey);
            previousY = y;
        }
        return;
    }

    if (diagramContainer.classList.contains('layout-quad')) {
        drawBusConnectors(entries, point, layerRect, scale);
        return;
    }

    for (const entry of entries) {
        if (!entry.pin || !entry.refs.port) continue;
        const start = point(entry.pin);
        const end = point(entry.refs.port);
        const direction = end.x < start.x ? -1 : 1;
        const dx = Math.abs(end.x - start.x);
        const dy = Math.abs(end.y - start.y);
        const radius = Math.min(12, dx / 2, dy / 2);
        const d = `M ${start.x} ${start.y} L ${start.x} ${end.y - radius} ` +
            `Q ${start.x} ${end.y} ${start.x + direction * radius} ${end.y} L ${end.x} ${end.y}`;
        topologySvg.appendChild(svgEl('path', {
            d,
            class: 'connector ' + connectorClass(entry.statusKey)
        }));
        // On the top rows the pin and the port can be almost vertically
        // aligned, and a marker at the horizontal midpoint would sit on top of
        // the port (and the wires of the rows below). Drop it onto the first,
        // longer vertical segment instead when that segment has room.
        let markerX = (start.x + end.x) / 2;
        let markerY = end.y;
        if (Math.abs(end.x - start.x) < 28 && end.y - 18 > start.y + 12) {
            markerX = start.x;
            markerY = clamp((start.y + end.y) / 2, start.y + 12, end.y - 18);
        }
        addConnectorMarker(topologySvg, markerX, markerY, entry.statusKey);
    }
}

/**
 * Two trunk groups: each wire drops from its manifold pin to its own bus row,
 * runs sideways to its own lane in the group's gutter, then down that lane and
 * across to the card's port. Within a group the pins, lanes and cards keep the
 * manifold order, and the bus rows step down towards the hub's centre (wires
 * heading left turn lower the further right their pin is, wires heading right
 * the further left), so no two wires cross and none runs over a card.
 */
function drawBusConnectors(entries, point, layerRect, scale) {
    const hubBottomY = (serverHub.getBoundingClientRect().bottom - layerRect.top) / scale;
    for (let group = 0; group < spineGutters.length; group += 1) {
        const wires = entries
            .filter(entry => entry.pin && entry.refs.port && Math.floor(entry.column / 2) === group)
            .sort((a, b) => a.pinIndex - b.pinIndex);
        if (wires.length === 0) continue;
        const gutterRect = spineGutters[group].getBoundingClientRect();
        const laneCenter = (gutterRect.left + gutterRect.width / 2 - layerRect.left) / scale;

        wires.forEach((entry, index) => {
            const start = point(entry.pin);
            const end = point(entry.refs.port);
            const laneX = laneCenter + (index - (wires.length - 1) / 2) * DIAGRAM_LANE_STEP;
            const row = group === 0 ? index : wires.length - 1 - index;
            const busY = hubBottomY + DIAGRAM_BUS_OFFSET + row * DIAGRAM_BUS_STEP;
            const toLane = laneX < start.x ? -1 : 1;
            const toPort = end.x < laneX ? -1 : 1;
            const across = Math.abs(laneX - start.x);
            const down = Math.max(0, end.y - busY);
            const turn = Math.min(6, across / 2, Math.max(0, (busY - start.y) / 2), down / 2);
            const radius = Math.min(12, Math.abs(end.x - laneX) / 2, down / 2);
            const d = `M ${start.x} ${start.y} L ${start.x} ${busY - turn} ` +
                `Q ${start.x} ${busY} ${start.x + toLane * turn} ${busY} ` +
                `L ${laneX - toLane * turn} ${busY} Q ${laneX} ${busY} ${laneX} ${busY + turn} ` +
                `L ${laneX} ${end.y - radius} ` +
                `Q ${laneX} ${end.y} ${laneX + toPort * radius} ${end.y} L ${end.x} ${end.y}`;
            topologySvg.appendChild(svgEl('path', {
                d,
                class: 'connector ' + connectorClass(entry.statusKey)
            }));
            addConnectorMarker(topologySvg, (laneX + end.x) / 2, end.y, entry.statusKey);
        });
    }
}

function scheduleDiagramDraw() {
    if (currentView !== 'diagram' || diagramContainer.classList.contains('hidden')) return;
    if (diagramFrame !== null) return;
    diagramFrame = requestAnimationFrame(() => {
        diagramFrame = null;
        layoutDiagram();
        drawConnectors();
    });
}

// Drop the user's pan/zoom and fit again, for changes that move the cards
// out from under it (a new filter, a different group layout).
function resetDiagramFraming() {
    diagramUserAdjusted = false;
    scheduleDiagramFit();
}

function scheduleDiagramFit() {
    if (currentView !== 'diagram' || diagramContainer.classList.contains('hidden')) return;
    if (diagramFitFrame !== null) return;
    diagramFitFrame = requestAnimationFrame(() => {
        diagramFitFrame = null;
        layoutDiagram();
        fitDiagram();
    });
}

function applyDiagramTransform() {
    diagramTransform.style.transform =
        `translate(${diagramPanX}px, ${diagramPanY}px) scale(${diagramZoom})`;
}

function updateZoomLabel() {
    setText(zoomLabel, Math.round(diagramZoom * 100) + '%');
}

function setDiagramZoom(next, centerX, centerY) {
    const zoom = clamp(next, 0.35, 2.5);
    diagramUserAdjusted = true;
    diagramNeedsFit = false;
    if (Math.abs(zoom - diagramZoom) < 0.0001) return;
    const cx = centerX === undefined ? diagramStage.clientWidth / 2 : centerX;
    const cy = centerY === undefined ? diagramStage.clientHeight / 2 : centerY;
    const factor = zoom / diagramZoom;
    diagramPanX = cx - (cx - diagramPanX) * factor;
    diagramPanY = cy - (cy - diagramPanY) * factor;
    diagramZoom = zoom;
    applyDiagramTransform();
    updateZoomLabel();
    scheduleDiagramDraw();
}

function fitDiagram() {
    diagramUserAdjusted = false;
    // The fit is now the current framing, so switching views must not fit
    // again and override a later user zoom/pan.
    diagramNeedsFit = false;
    const availableWidth = diagramStage.clientWidth;
    const contentWidth = topologyContent.offsetWidth || availableWidth;
    // Fit to width only: a tall host would otherwise shrink the whole diagram
    // until its text is unreadable. Anything below the fold is a drag away.
    let zoom = 1;
    if (availableWidth > 0 && contentWidth > 0) zoom = Math.min(zoom, availableWidth / contentWidth);
    diagramZoom = clamp(zoom, 0.35, 1.5);
    diagramPanX = Math.max(0, (availableWidth - contentWidth * diagramZoom) / 2);
    diagramPanY = 0;
    applyDiagramTransform();
    updateZoomLabel();
    scheduleDiagramDraw();
}

// --- Container detail dialog ----------------------------------------------

function detailMetricCard(label, fillClass) {
    const head = el('div', { className: 'modal-metric-head' }, [
        el('span', { text: label }),
        el('span')
    ]);
    const value = el('div', { className: 'modal-metric-val' });
    const fill = el('div', { className: 'bar-fill' + (fillClass ? ' ' + fillClass : '') });
    const card = el('div', { className: 'modal-metric-card' }, [
        head,
        value,
        el('div', { className: 'bar-track' }, [fill])
    ]);
    return { el: card, headValue: head.lastElementChild, value, fill };
}

function detailKvRow(label, valueNode, inline) {
    return el('div', { className: 'kv-row' + (inline ? ' inline' : '') }, [
        el('span', { className: 'kv-k', text: label }),
        valueNode
    ]);
}

function detailPmb(label) {
    const value = el('strong');
    const fill = el('div', { className: 'bar-fill bar-cpu' });
    return {
        el: el('div', { className: 'pmb-item' }, [
            el('div', { className: 'pmb-top' }, [el('span', { text: label }), value]),
            el('div', { className: 'bar-track' }, [fill])
        ]),
        value,
        fill
    };
}

function buildDetailContent(host, container) {
    const refs = {};

    refs.iconImg = el('img', { alt: '', decoding: 'async' });
    refs.iconImg.addEventListener('error', () => {
        if (refs.iconImg.dataset.fallback === '1') return;
        refs.iconImg.dataset.fallback = '1';
        refs.iconImg.src = CONTAINER_ICON;
    });
    const iconBox = el('div', { className: 'modal-icon-box' }, [refs.iconImg]);

    refs.nameEl = el('span', { className: 'modal-name', id: 'detail-dialog-title' });
    refs.stateLabel = el('span');
    refs.stateChip = el('span', { className: 'status-chip' }, [
        el('span', { className: 's-dot' }),
        refs.stateLabel
    ]);
    refs.parentLine = el('div', { className: 'modal-breadcrumb' });

    refs.close = el('button', {
        className: 'modal-close',
        type: 'button',
        title: 'Close',
        'aria-label': 'Close'
    }, [closeIcon()]);
    refs.close.addEventListener('click', closeContainerDialog);

    const header = el('div', { className: 'modal-header' }, [
        el('div', { className: 'modal-hero' }, [
            iconBox,
            el('div', { className: 'modal-title-group' }, [
                el('div', { className: 'modal-title-row' }, [refs.nameEl, refs.stateChip]),
                refs.parentLine
            ])
        ]),
        refs.close
    ]);

    refs.missing = el('div', { className: 'detail-missing hidden', role: 'status' });

    refs.cpuCard = detailMetricCard('CPU', 'bar-cpu');
    refs.memCard = detailMetricCard('Memory', 'bar-ram');
    const metricsRow = el('div', { className: 'modal-metrics-row' }, [
        refs.cpuCard.el,
        refs.memCard.el
    ]);

    refs.statusVal = el('span', { className: 'kv-v' });
    refs.imageVal = el('span', { className: 'kv-v' });
    refs.idVal = el('span', { className: 'kv-v muted' });
    refs.portsWrap = el('div', { className: 'port-chips' });
    const runtimeCard = el('div', { className: 'detail-card' }, [
        detailKvRow('Status', refs.statusVal),
        detailKvRow('Image', refs.imageVal),
        detailKvRow('Container ID', refs.idVal, true),
        el('div', { className: 'kv-row' }, [
            el('span', { className: 'kv-k', text: 'Published ports' }),
            refs.portsWrap
        ])
    ]);
    const runtimeCol = el('div', { className: 'modal-col' }, [
        el('span', { className: 'modal-col-label', text: 'Runtime details' }),
        runtimeCard
    ]);

    refs.parentIconImg = el('img', { alt: '', decoding: 'async' });
    refs.parentIconImg.addEventListener('error', () => {
        refs.parentIconImg.src = GENERIC_SERVER_ICON;
    });
    refs.parentName = el('span', { className: 'parent-host-name' });
    refs.parentChipLabel = el('span');
    refs.parentChip = el('span', { className: 'status-chip' }, [
        el('span', { className: 's-dot' }),
        refs.parentChipLabel
    ]);
    refs.parentUrl = el('span', { className: 'ph-v' });
    refs.parentOs = el('span', { className: 'ph-v' });
    refs.parentUptime = el('span', { className: 'ph-v' });

    refs.pmbCpu = detailPmb('CPU');
    refs.pmbRam = detailPmb('RAM');
    refs.pmbDisk = detailPmb('DISK');
    refs.pmbRam.fill.className = 'bar-fill bar-ram';
    refs.pmbDisk.fill.className = 'bar-fill bar-disk';

    const parentCard = el('div', { className: 'detail-card' }, [
        el('div', { className: 'parent-card-inner' }, [
            el('div', { className: 'parent-host-head' }, [
                el('div', { className: 'parent-host-id' }, [
                    refs.parentIconImg,
                    refs.parentName
                ]),
                refs.parentChip
            ]),
            el('div', { className: 'parent-host-rows' }, [
                el('div', { className: 'ph-row' }, [
                    el('span', { className: 'ph-k', text: 'Agent URL' }),
                    refs.parentUrl
                ]),
                el('div', { className: 'ph-row' }, [
                    el('span', { className: 'ph-k', text: 'OS / Arch' }),
                    refs.parentOs
                ]),
                el('div', { className: 'ph-row' }, [
                    el('span', { className: 'ph-k', text: 'Uptime' }),
                    refs.parentUptime
                ])
            ]),
            el('div', { className: 'parent-mini-bars' }, [
                refs.pmbCpu.el,
                refs.pmbRam.el,
                refs.pmbDisk.el
            ])
        ])
    ]);
    const parentCol = el('div', { className: 'modal-col' }, [
        el('span', { className: 'modal-col-label', text: 'Parent host' }),
        parentCard
    ]);

    const columns = el('div', { className: 'modal-columns' }, [runtimeCol, parentCol]);
    detailContent.replaceChildren(header, refs.missing, metricsRow, columns);
    detailRefs = refs;

    setDetailIcon(refs, container);
    refs.parentIconUrl = hostIconUrl(host);
    setImgSrc(refs.parentIconImg, refs.parentIconUrl);
}

function updatePortChips(wrap, ports) {
    const raw = str(ports).trim();
    if (wrap.dataset.signature === raw) return;
    wrap.dataset.signature = raw;
    wrap.replaceChildren();
    if (!raw || raw.toLowerCase() === 'none') {
        wrap.appendChild(el('span', { className: 'kv-v muted', text: 'None exposed' }));
        return;
    }
    for (const port of raw.split(',').map(part => part.trim()).filter(Boolean)) {
        wrap.appendChild(el('span', { className: 'port-chip' }, [linkIcon(), port]));
    }
}

function updateDetailChip(chipEl, labelEl, text, chipClass) {
    const cls = 'status-chip ' + chipClass;
    if (chipEl.className !== cls) chipEl.className = cls;
    setText(labelEl, text);
}

function updateDetailParentLine(host) {
    const refs = detailRefs;
    if (!refs) return;
    if (!host) return;
    const signature = `${host.id}|${str(host.name)}|${str(host.hostname)}`;
    if (refs.parentLine.dataset.signature === signature) return;
    refs.parentLine.dataset.signature = signature;
    refs.parentLine.replaceChildren(
        el('span', {}, ['on ', el('strong', { text: str(host.name).trim() || 'Unnamed host' })]),
        el('span', { text: '\u00b7' }),
        el('span', { className: 'mono', text: str(host.hostname).trim() || 'unknown' })
    );
}

function updateDetailDialog() {
    if (!openDetail || !detailRefs || detailModal.classList.contains('hidden')) return;
    const refs = detailRefs;
    const liveHost = findHostById(openDetail.hostId);
    const container = liveHost ? findContainerByKey(liveHost, openDetail.key) : null;
    const missing = !liveHost || !container;
    // Keep the last-seen host around: when the host disappears the banner says
    // these are the last values seen, so the parent panel keeps showing them
    // instead of switching to dashes.
    if (liveHost) openDetail.host = liveHost;
    const host = liveHost || openDetail.host || null;

    refs.missing.classList.toggle('hidden', !missing);
    if (missing) {
        setText(refs.missing, !liveHost
            ? 'This host is no longer present. The values below are the last ones seen.'
            : 'This container is no longer present on the host. The values below are the last ones seen.');
    }

    if (container) {
        const name = containerName(container);
        openDetail.name = name;
        const state = str(container.state).toLowerCase();
        setText(refs.nameEl, name);
        updateDetailChip(refs.stateChip, refs.stateLabel, stateLabel(state),
            state === 'running' ? 'online' : (state === 'restarting' || state === 'dead' ? 'offline' : 'neutral'));
        setDetailIcon(refs, container);

        const cpu = num(container.cpu_usage);
        const cores = host ? num(host.cpu_cores) : 0;
        setText(refs.cpuCard.headValue, cores > 0 ? `${cores}c host` : 'host');
        setText(refs.cpuCard.value, formatPercent(cpu));
        setBarWidth(refs.cpuCard.fill, cpu);

        const memUsed = num(container.memory_usage);
        const memTotal = host ? num(host.mem_total) : 0;
        const memPct = memTotal > 0 ? (memUsed / memTotal) * 100 : 0;
        setText(refs.memCard.headValue,
            (memTotal > 0 ? formatPercent(memPct) + ' \u00b7 ' : '') + (memTotal > 0 ? formatBytesCompact(memTotal) : 'host total'));
        setText(refs.memCard.value, formatBytes(memUsed));
        setBarWidth(refs.memCard.fill, memPct);

        const statusText = str(container.status_str).trim() || stateLabel(state);
        setText(refs.statusVal, statusText);
        const statusClass = 'kv-v' + (state === 'running' ? ' good' : (state === 'restarting' || state === 'dead' ? ' danger' : ''));
        if (refs.statusVal.className !== statusClass) refs.statusVal.className = statusClass;
        setText(refs.imageVal, str(container.image) || '—');
        setText(refs.idVal, str(container.container_id).trim() || '—');
        updatePortChips(refs.portsWrap, container.ports);
    } else {
        updateDetailChip(refs.stateChip, refs.stateLabel, 'No longer present', 'neutral');
    }

    updateDetailParentLine(host);

    if (host) {
        if (liveHost) {
            const status = hostStatus(host);
            updateDetailChip(refs.parentChip, refs.parentChipLabel, status.text, status.chip);
        } else {
            updateDetailChip(refs.parentChip, refs.parentChipLabel, 'No longer present', 'neutral');
        }
        setText(refs.parentName, str(host.name).trim() || 'Unnamed host');
        const parentIconUrl = hostIconUrl(host);
        if (refs.parentIconUrl !== parentIconUrl) {
            refs.parentIconUrl = parentIconUrl;
            setImgSrc(refs.parentIconImg, parentIconUrl);
        }
        setText(refs.parentUrl, str(host.url).trim() || '—');
        const osArch = [hostOsName(host), str(host.arch).trim()].filter(Boolean).join(' \u00b7 ') || '—';
        setText(refs.parentOs, osArch);
        setText(refs.parentUptime, num(host.uptime) > 0 ? formatUptime(host.uptime) : '—');

        const cpu = num(host.cpu_usage);
        const mem = num(host.mem_percent);
        const disk = diskPercent(host);
        setText(refs.pmbCpu.value, formatPercent(cpu));
        setBarWidth(refs.pmbCpu.fill, cpu);
        setText(refs.pmbRam.value, formatPercent(mem));
        setBarWidth(refs.pmbRam.fill, mem);
        setText(refs.pmbDisk.value, formatPercent(disk));
        setBarWidth(refs.pmbDisk.fill, disk);
        const diskClass = 'bar-fill ' + (disk >= 70 ? 'bar-disk-high' : 'bar-disk');
        if (refs.pmbDisk.fill.className !== diskClass) refs.pmbDisk.fill.className = diskClass;

        setText(detailFooterMeta, `Container inspector \u00b7 ${str(host.name).trim() || 'Unnamed host'}`);
    }
}

function openContainerDialog(hostId, key) {
    const host = findHostById(hostId);
    if (!host) return;
    const container = findContainerByKey(host, key);
    if (!container) return;

    openDetail = {
        hostId: num(hostId),
        key: str(key),
        name: containerName(container),
        hostName: str(host.name),
        host: host
    };
    detailReturnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    buildDetailContent(host, container);
    detailModal.classList.remove('hidden');
    updateDetailDialog();
    detailModal.focus();
}

function closeContainerDialog() {
    if (detailModal.classList.contains('hidden')) return;
    detailModal.classList.add('hidden');
    openDetail = null;
    detailRefs = null;
    const target = detailReturnFocus;
    detailReturnFocus = null;
    if (target && target.isConnected) {
        target.focus();
        if (document.activeElement === target) return;
    }
    // The tile that opened the dialog can vanish or be hidden while it is
    // open (host removed, container stopped, filter changed), so fall back to
    // the view switcher.
    (currentView === 'diagram' ? diagramViewBtn : gridViewBtn).focus();
}

/**
 * Trap Tab inside an open modal. The dialog itself takes focus on open, and a
 * click on inert text can drop focus to <body>, so anything outside the dialog
 * is pulled back to the first (or last, with Shift) control.
 */
function trapModalFocus(modal, event) {
    if (event.key !== 'Tab' || modal.classList.contains('hidden')) return;
    const focusable = Array.from(modal.querySelectorAll(
        'button, [href], input, select, textarea, [tabindex]:not([tabindex="-1"])'
    )).filter(node => !node.disabled && node.offsetParent !== null);
    if (focusable.length === 0) {
        event.preventDefault();
        modal.focus();
        return;
    }
    const first = focusable[0];
    const last = focusable[focusable.length - 1];
    const active = document.activeElement;
    if (!modal.contains(active)) {
        event.preventDefault();
        (event.shiftKey ? last : first).focus();
    } else if (event.shiftKey && (active === first || active === modal)) {
        event.preventDefault();
        last.focus();
    } else if (!event.shiftKey && active === last) {
        event.preventDefault();
        first.focus();
    }
}

/**
 * Close a modal only when the backdrop itself was pressed and clicked. A
 * text-selection drag that starts inside the dialog and ends over the backdrop
 * fires a click targeted at the backdrop, and must not close the dialog.
 */
function wireBackdropClose(modal, closeFn) {
    let startedOnBackdrop = false;
    modal.addEventListener('pointerdown', (event) => {
        startedOnBackdrop = event.target === modal;
    });
    modal.addEventListener('click', (event) => {
        const onBackdrop = startedOnBackdrop && event.target === modal;
        startedOnBackdrop = false;
        if (onBackdrop) closeFn();
    });
}

// --- Data loading ---------------------------------------------------------

/**
 * Drop any in-flight response: a mutation happened, so data fetched before it
 * must not overwrite what we render after the mutation.
 */
function invalidateHostsData() {
    dataEpoch += 1;
    lastHostsSignature = '';
}

async function fetchHosts() {
    if (sessionExpired) return;
    if (fetchInFlight) {
        refetchPending = true;
        return;
    }

    fetchInFlight = true;
    const epoch = dataEpoch;
    try {
        const res = await apiFetch('/api/hosts');
        if (!res.ok) {
            showToast(`Failed to load hosts (HTTP ${res.status})`);
            showLoaderError('Could not load hosts. Retrying on the next poll…');
            return;
        }
        const hosts = await res.json();
        if (epoch !== dataEpoch) {
            refetchPending = true;
            return;
        }

        lastHostsData = Array.isArray(hosts) ? hosts.filter(isRecord) : [];
        const firstLoad = hostsLoadState !== 'ready';
        hostsLoadState = 'ready';
        hostsLoadMessage = '';
        const signature = JSON.stringify(lastHostsData);
        updateStoppedUi();
        updatePollIndicator();
        if (firstLoad || signature !== lastHostsSignature) {
            lastHostsSignature = signature;
            renderCurrentView();
        }
    } catch (err) {
        if (!(err instanceof SessionExpiredError)) {
            console.error('Failed to fetch hosts:', err);
            showToast('Failed to reach the server');
            showLoaderError('Could not reach the server. Retrying on the next poll…');
        }
    } finally {
        fetchInFlight = false;
        if (refetchPending && !sessionExpired) {
            refetchPending = false;
            fetchHosts();
        }
    }
}

async function refreshAfterMutation() {
    invalidateHostsData();
    await fetchHosts();
}

function renderCurrentView() {
    if (currentView === 'diagram') renderDiagram(lastHostsData);
    else renderHosts(lastHostsData);
    updateFingerprintDialog();
}

// --- Poll indicator -------------------------------------------------------

function latestLastSeen(hosts) {
    let latest = 0;
    for (const host of hosts) {
        const ms = Date.parse(str(host.last_seen));
        if (Number.isFinite(ms) && ms > latest) latest = ms;
    }
    return latest;
}

function updatePollIndicator() {
    const latest = latestLastSeen(lastHostsData);
    setText(pollText, latest > 0
        ? `Polled ${relativeTime(latest)} \u00b7 every 15s`
        : 'Never polled \u00b7 every 15s');
}

/**
 * Keep "last seen" / "last known" lines ticking even when no poll changes the
 * data (for example every host is offline). Text-only, and only when the text
 * actually changes.
 */
function refreshRelativeTimes() {
    if (lastHostsData.length === 0) return;
    const hosts = new Map();
    for (const host of lastHostsData) hosts.set(num(host.id), host);
    for (const map of [gridCards, diagramCards]) {
        for (const entry of map.values()) {
            const host = hosts.get(entry.hostId);
            if (!host || entry.el.classList.contains('hidden')) continue;
            if (entry.statusKey === 'offline') {
                setText(entry.refs.offlineSeen, 'Last seen ' + relativeTime(host.last_seen));
            } else if (entry.statusKey === 'cert_mismatch' || entry.statusKey === 'unauthorized') {
                setText(entry.refs.staleTime, 'Last known \u00b7 ' + relativeTime(host.last_seen));
            }
        }
    }
}

/**
 * Show the first-fetch state (loading or error) in both views. The markup
 * loader lives inside the grid, so the diagram's empty-state slot mirrors it:
 * a page that opens on the diagram with a failing server still explains itself.
 */
function renderLoadState() {
    const loader = document.getElementById('main-loader');
    if (hostsLoadState === 'ready') {
        if (loader) loader.remove();
        if (diagramEmptyEl) diagramEmptyEl.classList.remove('loader-error');
        return;
    }

    const error = hostsLoadState === 'error';
    const message = error ? hostsLoadMessage : 'Loading\u2026';

    let node = loader;
    if (!node) {
        node = el('div', { className: 'loader', id: 'main-loader' });
        hostsGrid.appendChild(node);
    }
    node.classList.toggle('loader-error', error);
    setText(node, message);

    setDiagramEmpty(message);
    if (diagramEmptyEl) diagramEmptyEl.classList.toggle('loader-error', error);
}

// The first fetch can fail (server restarting, network blip). Until one
// succeeds there are no cards to look at, so the error goes into the active
// view; later failures only toast because the last data stays on screen.
function showLoaderError(message) {
    if (hostsLoadState === 'ready') return;
    hostsLoadState = 'error';
    hostsLoadMessage = str(message);
    renderLoadState();
}

function updateStoppedUi() {
    setText(showStoppedLabel, `Show stopped (${countStopped(lastHostsData)})`);
    showStoppedBtn.setAttribute('aria-pressed', String(showStopped));
    showStoppedBtn.title = showStopped ? 'Hide stopped containers' : 'Show stopped containers';
}

// --- Interactions: host actions ------------------------------------------

async function deleteHost(id) {
    if (!id) return;
    if (!confirm('Are you sure you want to remove this host?')) return;

    try {
        const res = await apiFetch(`/api/hosts?id=${encodeURIComponent(id)}`, { method: 'DELETE' });
        if (!res.ok) {
            showToast(await responseError(res));
            return;
        }
        await refreshAfterMutation();
    } catch (err) {
        if (!(err instanceof SessionExpiredError)) {
            showToast('Failed to remove host');
        }
    }
}

// Hosts with a trust request on the wire. Their "Trust cert" buttons stay
// disabled until it settles, including buttons a re-render recreates.
const trustInFlight = new Set();

function setTrustButtonsDisabled(id, disabled) {
    for (const btn of document.querySelectorAll('button[data-action="trust-host"]')) {
        if (num(btn.dataset.hostId) === id) btn.disabled = disabled;
    }
}

async function trustHost(id) {
    if (!id || trustInFlight.has(id)) return;

    const host = findHostById(id);
    const pending = host ? str(host.pending_fingerprint).trim() : '';
    if (!pending) {
        showToast('The agent has not presented a new certificate yet.');
        return;
    }

    const confirmed = confirm(
        'Trust the new TLS certificate for this host?\n\n' +
        'New fingerprint:\n' + pending + '\n\n' +
        "Compare it with the fingerprint printed in the agent's startup log " +
        'before accepting.'
    );
    if (!confirmed || trustInFlight.has(id)) return;

    trustInFlight.add(id);
    setTrustButtonsDisabled(id, true);
    try {
        const res = await apiFetch(`/api/hosts/trust?id=${encodeURIComponent(id)}`, {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ fingerprint: pending })
        });
        if (!res.ok) {
            showToast(await responseError(res));
            return;
        }
        await refreshAfterMutation();
    } catch (err) {
        if (!(err instanceof SessionExpiredError)) {
            showToast('Failed to trust the new certificate');
        }
    } finally {
        trustInFlight.delete(id);
        // Back to what the banner says for the host now: still disabled when
        // there is no pending certificate left to trust.
        const current = findHostById(id);
        setTrustButtonsDisabled(id, !(current && str(current.pending_fingerprint).trim()));
    }
}

function closeAllHostMenus() {
    for (const menu of document.querySelectorAll('.host-menu')) {
        menu.classList.add('hidden');
        const card = menu.closest('.host-node');
        const btn = card ? card.querySelector('.host-menu-btn') : null;
        if (btn) btn.setAttribute('aria-expanded', 'false');
    }
}

function toggleHostMenu(button) {
    const card = button.closest('.host-node');
    if (!card) return;
    const menu = card.querySelector('.host-menu');
    if (!menu) return;
    const wasOpen = !menu.classList.contains('hidden');
    closeAllHostMenus();
    if (wasOpen) return;
    menu.classList.remove('hidden');
    button.setAttribute('aria-expanded', 'true');
}

document.addEventListener('click', (event) => {
    const target = event.target instanceof Element ? event.target : null;
    if (!target) return;

    const menuBtn = target.closest('.host-menu-btn');
    if (menuBtn) {
        toggleHostMenu(menuBtn);
        return;
    }

    const actionBtn = target.closest('button[data-action]');
    if (actionBtn) {
        const action = actionBtn.dataset.action;
        closeAllHostMenus();
        if (action === 'delete-host') {
            deleteHost(num(actionBtn.dataset.hostId));
            return;
        }
        if (action === 'trust-host') {
            trustHost(num(actionBtn.dataset.hostId));
            return;
        }
        if (action === 'show-fingerprint') {
            // Opened from the badge, focus returns to it; from the menu item
            // (hidden once the dialog opens), to the card's menu button.
            const card = actionBtn.closest('.host-node');
            const opener = actionBtn.classList.contains('tls-tag')
                ? actionBtn
                : (card ? card.querySelector('.host-menu-btn') : null);
            openFingerprintDialog(num(actionBtn.dataset.hostId), opener);
            return;
        }
        if (action === 'zoom-out') {
            setDiagramZoom(diagramZoom / 1.15);
            return;
        }
        if (action === 'zoom-in') {
            setDiagramZoom(diagramZoom * 1.15);
            return;
        }
        if (action === 'zoom-fit') {
            fitDiagram();
            return;
        }
    }

    const tile = target.closest('.c-tile');
    if (tile) {
        openContainerDialog(num(tile.dataset.hostId), tile.dataset.containerKey);
        return;
    }

    closeAllHostMenus();
});

// --- Fingerprint modal ----------------------------------------------------

/**
 * Render the fingerprint as "AB:" text nodes, each followed by a <wbr>, so a
 * narrow dialog wraps between byte pairs instead of inside one. textContent
 * stays exactly the fingerprint, which is what gets copied.
 */
function setFingerprintValue(fingerprint) {
    const nodes = [];
    const parts = fingerprint.split(':');
    parts.forEach((part, index) => {
        const last = index === parts.length - 1;
        nodes.push(document.createTextNode(last ? part : part + ':'));
        if (!last) nodes.push(document.createElement('wbr'));
    });
    fingerprintValue.replaceChildren(...nodes);
}

// Fill the dialog from the live host. The copy button label is reset only
// when the fingerprint itself changed, so a poll does not wipe "Copied".
function fillFingerprintDialog(host) {
    const name = str(host.name).trim() || 'Unnamed host';
    const fingerprint = str(host.cert_fingerprint).trim();
    setText(fingerprintHost, fingerprint
        ? `SHA-256 fingerprint of the TLS certificate pinned for ${name}.`
        : `No certificate is pinned for ${name} yet. It is pinned on the first successful poll.`);
    setText(fingerprintAgent, str(host.url).trim() || '—');
    if (fingerprint === fingerprintShown) return;
    fingerprintShown = fingerprint;
    setFingerprintValue(fingerprint);
    fingerprintValue.classList.toggle('hidden', !fingerprint);
    fingerprintHint.classList.toggle('hidden', !fingerprint);
    copyFingerprintBtn.classList.toggle('hidden', !fingerprint);
    setText(copyFingerprintBtn, 'Copy fingerprint');
}

function openFingerprintDialog(hostId, opener) {
    const host = findHostById(hostId);
    if (!host) return;
    fingerprintHostId = num(hostId);
    // Force a full fill, including the copy button label.
    fingerprintShown = null;
    fillFingerprintDialog(host);
    fingerprintReturnFocus = opener;
    fingerprintModal.classList.remove('hidden');
    fingerprintModal.focus();
}

// Called after every render: the host may have been pinned, re-pinned or
// deleted while the dialog was open.
function updateFingerprintDialog() {
    if (fingerprintHostId === null || fingerprintModal.classList.contains('hidden')) return;
    const host = findHostById(fingerprintHostId);
    if (!host) {
        closeFingerprintDialog();
        return;
    }
    fillFingerprintDialog(host);
}

function closeFingerprintDialog() {
    if (fingerprintModal.classList.contains('hidden')) return;
    fingerprintModal.classList.add('hidden');
    fingerprintHostId = null;
    const target = fingerprintReturnFocus;
    fingerprintReturnFocus = null;
    if (target && target.isConnected) {
        target.focus();
        if (document.activeElement === target) return;
    }
    (currentView === 'diagram' ? diagramViewBtn : gridViewBtn).focus();
}

async function copyFingerprint() {
    const text = fingerprintValue.textContent;
    if (!text) return;
    const hostId = fingerprintHostId;
    let copied = false;
    // The Clipboard API only exists in secure contexts, and the UI is often
    // reached over plain HTTP on a LAN, so fall back to selecting the text
    // and using the legacy copy command.
    if (navigator.clipboard && window.isSecureContext) {
        try {
            await navigator.clipboard.writeText(text);
            copied = true;
        } catch {
            copied = false;
        }
        // The dialog may have been closed, or moved on to another fingerprint,
        // while the clipboard write was pending.
        if (fingerprintModal.classList.contains('hidden') || fingerprintHostId !== hostId ||
            fingerprintShown !== text) {
            return;
        }
    }
    if (!copied) {
        const selection = window.getSelection();
        const range = document.createRange();
        range.selectNodeContents(fingerprintValue);
        selection.removeAllRanges();
        selection.addRange(range);
        try {
            copied = document.execCommand('copy');
        } catch {
            copied = false;
        }
        // Keep the selection only when the user still has to copy by hand.
        if (copied) selection.removeAllRanges();
    }
    setText(copyFingerprintBtn, copied ? 'Copied' : 'Select the text above to copy it');
}

copyFingerprintBtn.addEventListener('click', copyFingerprint);
closeFingerprintBtn.addEventListener('click', closeFingerprintDialog);
wireBackdropClose(fingerprintModal, closeFingerprintDialog);

// --- Add host modal -------------------------------------------------------

function setFormError(message) {
    formError.textContent = message;
    formError.classList.remove('hidden');
}

function clearFormError() {
    formError.textContent = '';
    formError.classList.add('hidden');
}

function openAddModal() {
    clearFormError();
    addReturnFocus = document.activeElement instanceof HTMLElement ? document.activeElement : null;
    addModal.classList.remove('hidden');
    addModal.focus();
}

function closeAddModal() {
    if (addModal.classList.contains('hidden')) return;
    addModal.classList.add('hidden');
    clearFormError();
    const target = addReturnFocus;
    addReturnFocus = null;
    if (target && target.isConnected) {
        target.focus();
        if (document.activeElement === target) return;
    }
    // The opener can disappear or be hidden while the modal is open; keep
    // focus in the page.
    addHostBtn.focus();
}

addHostBtn.addEventListener('click', openAddModal);

closeAddBtn.addEventListener('click', closeAddModal);

wireBackdropClose(addModal, closeAddModal);

form.addEventListener('submit', async (event) => {
    event.preventDefault();
    clearFormError();

    const name = document.getElementById('host-name').value.trim();
    const url = document.getElementById('host-url').value.trim();
    const token = document.getElementById('host-token').value;
    const submitBtn = form.querySelector('button[type="submit"]');

    submitBtn.disabled = true;
    submitBtn.textContent = 'Adding...';

    try {
        const res = await apiFetch('/api/hosts', {
            method: 'POST',
            headers: { 'Content-Type': 'application/json' },
            body: JSON.stringify({ name, url, token })
        });
        if (!res.ok) {
            // Includes 409 duplicate-URL responses; show the server's text.
            setFormError(await responseError(res));
            return;
        }
        form.reset();
        closeAddModal();
        await refreshAfterMutation();
    } catch (err) {
        if (err instanceof SessionExpiredError) {
            setFormError('Session expired, reload the page');
        } else {
            setFormError('Could not reach the server.');
        }
    } finally {
        submitBtn.disabled = false;
        submitBtn.textContent = 'Connect host';
    }
});

// --- View toggle ----------------------------------------------------------

function syncViewUi() {
    const isGrid = currentView === 'grid';
    gridViewBtn.classList.toggle('active', isGrid);
    diagramViewBtn.classList.toggle('active', !isGrid);
    gridViewBtn.setAttribute('aria-pressed', String(isGrid));
    diagramViewBtn.setAttribute('aria-pressed', String(!isGrid));
    hostsGrid.classList.toggle('hidden', !isGrid);
    diagramContainer.classList.toggle('hidden', isGrid);
}

function setView(view, options) {
    const opts = options || {};
    if (view !== 'grid' && view !== 'diagram') return;
    currentView = view;
    syncViewUi();
    if (opts.persist !== false) saveViewPreference(view);

    if (view === 'diagram') {
        renderDiagram(lastHostsData);
        if (diagramNeedsFit || !diagramUserAdjusted) {
            diagramNeedsFit = false;
            requestAnimationFrame(() => {
                layoutDiagram();
                fitDiagram();
            });
        } else {
            scheduleDiagramDraw();
        }
    } else {
        renderHosts(lastHostsData);
    }
    updatePollIndicator();
}

gridViewBtn.addEventListener('click', () => setView('grid'));
diagramViewBtn.addEventListener('click', () => setView('diagram'));

// --- Filter / show stopped ------------------------------------------------

filterInput.addEventListener('input', () => {
    filterQuery = filterInput.value;
    renderCurrentView();
    resetDiagramFraming();
});

filterInput.addEventListener('keydown', (event) => {
    if (event.key !== 'Escape') return;
    if (filterInput.value !== '') {
        filterInput.value = '';
        filterQuery = '';
        renderCurrentView();
        resetDiagramFraming();
    } else {
        filterInput.blur();
    }
    event.stopPropagation();
});

showStoppedBtn.addEventListener('click', () => {
    showStopped = !showStopped;
    updateStoppedUi();
    renderCurrentView();
});

// --- Diagram zoom / pan ---------------------------------------------------

diagramStage.addEventListener('pointerdown', (event) => {
    if (event.button !== 0) return;
    if (window.matchMedia('(max-width: 639px)').matches) return;
    const target = event.target instanceof Element ? event.target : null;
    if (target && target.closest('.host-node, .server-hub, .canvas-hud, button, a, input')) return;
    panGesture = {
        id: event.pointerId,
        startX: event.clientX,
        startY: event.clientY,
        panX: diagramPanX,
        panY: diagramPanY
    };
    diagramStage.setPointerCapture(event.pointerId);
    diagramStage.classList.add('panning');
    event.preventDefault();
});

diagramStage.addEventListener('pointermove', (event) => {
    if (!panGesture || event.pointerId !== panGesture.id) return;
    diagramUserAdjusted = true;
    diagramNeedsFit = false;
    diagramPanX = panGesture.panX + (event.clientX - panGesture.startX);
    diagramPanY = panGesture.panY + (event.clientY - panGesture.startY);
    applyDiagramTransform();
});

function endPan(event) {
    if (!panGesture || (event && event.pointerId !== panGesture.id)) return;
    if (diagramStage.hasPointerCapture(panGesture.id)) {
        diagramStage.releasePointerCapture(panGesture.id);
    }
    panGesture = null;
    diagramStage.classList.remove('panning');
}

diagramStage.addEventListener('pointerup', endPan);
diagramStage.addEventListener('pointercancel', endPan);

function panDiagramBy(dx, dy) {
    if (dx === 0 && dy === 0) return;
    diagramUserAdjusted = true;
    diagramNeedsFit = false;
    diagramPanX -= dx;
    diagramPanY -= dy;
    applyDiagramTransform();
}

// The stage clips with overflow:hidden, but the browser still scrolls it to
// bring a focused off-screen tile into view, and Fit only resets the pan.
// Fold any such scroll into the pan so the transform stays the only offset.
diagramStage.addEventListener('scroll', () => {
    const dx = diagramStage.scrollLeft;
    const dy = diagramStage.scrollTop;
    if (dx === 0 && dy === 0) return;
    diagramStage.scrollLeft = 0;
    diagramStage.scrollTop = 0;
    panDiagramBy(dx, dy);
});

// A plain wheel or trackpad scroll pans (shift turns a vertical wheel
// horizontal); ctrl+wheel, which is also what a trackpad pinch reports,
// zooms around the cursor.
window.addEventListener('wheel', (event) => {
    if (currentView !== 'diagram' || diagramContainer.classList.contains('hidden')) return;
    if (window.matchMedia('(max-width: 639px)').matches) return;
    const target = event.target instanceof Element ? event.target : null;
    if (!target || !target.closest('#diagram-container')) return;
    event.preventDefault();
    if (event.ctrlKey) {
        const stageRect = diagramStage.getBoundingClientRect();
        setDiagramZoom(
            diagramZoom * (event.deltaY < 0 ? 1.1 : 0.9),
            event.clientX - stageRect.left,
            event.clientY - stageRect.top
        );
        return;
    }
    let scale = 1;
    if (event.deltaMode === 1) scale = 16;
    else if (event.deltaMode === 2) scale = diagramStage.clientHeight || 1;
    let dx = event.deltaX * scale;
    let dy = event.deltaY * scale;
    if (event.shiftKey && dx === 0) {
        dx = dy;
        dy = 0;
    }
    panDiagramBy(dx, dy);
}, { passive: false });

// --- Detail modal wiring --------------------------------------------------

wireBackdropClose(detailModal, closeContainerDialog);

document.addEventListener('keydown', (event) => {
    if (!detailModal.classList.contains('hidden')) trapModalFocus(detailModal, event);
    else if (!addModal.classList.contains('hidden')) trapModalFocus(addModal, event);
    else if (!fingerprintModal.classList.contains('hidden')) trapModalFocus(fingerprintModal, event);
});

// --- Global keyboard ------------------------------------------------------

document.addEventListener('keydown', (event) => {
    if (event.key === 'Escape') {
        if (!detailModal.classList.contains('hidden')) {
            closeContainerDialog();
            return;
        }
        if (!addModal.classList.contains('hidden')) {
            closeAddModal();
            return;
        }
        if (!fingerprintModal.classList.contains('hidden')) {
            closeFingerprintDialog();
            return;
        }
        if (document.querySelector('.host-menu:not(.hidden)')) {
            const openMenu = document.querySelector('.host-menu:not(.hidden)');
            const card = openMenu.closest('.host-node');
            const menuBtn = card ? card.querySelector('.host-menu-btn') : null;
            closeAllHostMenus();
            // Returning focus to the button keeps keyboard users where they
            // were instead of dropping them back to <body>.
            if (menuBtn) menuBtn.focus();
            return;
        }
    }

    if (event.key !== '/' || event.ctrlKey || event.metaKey || event.altKey) return;
    const target = event.target;
    const tag = target && target.tagName ? target.tagName.toLowerCase() : '';
    if (tag === 'input' || tag === 'textarea' || tag === 'select' ||
        (target && target.isContentEditable) ||
        !detailModal.classList.contains('hidden') ||
        !addModal.classList.contains('hidden') ||
        !fingerprintModal.classList.contains('hidden')) {
        return;
    }
    event.preventDefault();
    filterInput.focus();
    filterInput.select();
});

// --- Layout observers -----------------------------------------------------

function updateTopbarHeight() {
    const height = topbar ? topbar.offsetHeight : 56;
    document.documentElement.style.setProperty('--topbar-height', height + 'px');
}

const topbarObserver = new ResizeObserver(updateTopbarHeight);
topbarObserver.observe(topbar);

const diagramObserver = new ResizeObserver(() => {
    if (!diagramUserAdjusted) scheduleDiagramFit();
    else scheduleDiagramDraw();
});
diagramObserver.observe(diagramStage);
diagramObserver.observe(topologyContent);

window.addEventListener('resize', () => {
    updateTopbarHeight();
    if (!diagramUserAdjusted) scheduleDiagramFit();
    else scheduleDiagramDraw();
});

// --- Startup --------------------------------------------------------------

syncViewUi();
renderLoadState();
updateTopbarHeight();
updateStoppedUi();
updatePollIndicator();
applyDiagramTransform();
updateZoomLabel();

fetchHosts();
pollTimer = setInterval(() => {
    if (document.hidden) return; // don't poll in the background
    fetchHosts();
}, 5000);

indicatorTimer = setInterval(() => {
    updatePollIndicator();
    refreshRelativeTimes();
}, 1000);

document.addEventListener('visibilitychange', () => {
    if (!document.hidden) {
        updatePollIndicator();
        fetchHosts();
    }
});

if (document.fonts && document.fonts.ready) {
    const onFontsLoaded = () => {
        diagramFontsPending = true;
        scheduleDiagramDraw();
        rebalanceWingsAfterFonts();
    };
    document.fonts.ready.then(onFontsLoaded);
    // Fonts first used after the initial load (JetBrains Mono appears with
    // the first cards) arrive as a later batch.
    document.fonts.addEventListener('loadingdone', onFontsLoaded);
}
