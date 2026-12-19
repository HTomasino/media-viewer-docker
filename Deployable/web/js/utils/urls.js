/**
 * ResourceManager - Centralized object URL lifecycle management
 * Replaces duplicate registry code in script.js
 */

export class ResourceManager {
    constructor() {
        this.registry = new Set();
    }
    
    /**
     * Create an object URL and track it for cleanup.
     * @param {Blob|File} blob - Blob or File to create URL for
     * @returns {string} - Object URL
     */
    createUrl(blob) {
        const url = URL.createObjectURL(blob);
        this.registry.add(url);
        return url;
    }
    
    /**
     * Revoke a specific object URL.
     * @param {string} url - URL to revoke
     */
    revoke(url) {
        if (typeof url === 'string' && url.startsWith('blob:')) {
            URL.revokeObjectURL(url);
            this.registry.delete(url);
        }
    }
    
    /**
     * Revoke all tracked object URLs.
     */
    revokeAll() {
        this.registry.forEach(url => URL.revokeObjectURL(url));
        this.registry.clear();
    }
    
    /**
     * Get count of tracked URLs (for debugging).
     * @returns {number}
     */
    getTrackedCount() {
        return this.registry.size;
    }
}

// Singleton instance for app-wide use
export const resourceManager = new ResourceManager();

/**
 * Attach automatic retry-on-error to a media element (<img> or <video>).
 *
 * When the element's load fails (error event), the src is re-assigned after
 * a short backoff, up to `maxRetries` times. This transparently recovers
 * transient load failures — a dropped connection mid-stream, a backend
 * briefly busy during a scan, a thumbnail still being generated when the
 * gallery first paints. After exhausting retries, `onGiveUp` (if provided)
 * runs so the caller can show its existing error/placeholder UI.
 *
 * NO cache-bust query param: media/thumbnail endpoints are network-only
 * (not SW-cached) and the browser HTTP cache doesn't store error responses,
 * so a plain re-fetch already hits the network. Adding `?_retry=N` would
 * cache a SUCCESSFUL retry under a param'd key that future normal loads
 * (without the param) would miss — pure cache-poisoning loss. Instead, the
 * reload is forced by briefly clearing `src` to '' before re-assigning,
 * which kicks a fresh fetch/decode for every scheme (http, blob:, data:).
 *
 * IDEMPOTENT PER ELEMENT: if called again on the same element (e.g. the
 * modal reuses one <img> across navigations), any prior attachment is torn
 * down first — its listener is removed and its pending timer cancelled — so
 * listeners and retry closures never accumulate, and a stale timer from a
 * previous URL can never fire and clobber the new src. Callers should still
 * invoke the returned disposer on teardown (e.g. component cleanup) to drop
 * the listener when the element is no longer used.
 *
 * CONCURRENCY GATE: a shared per-origin in-flight counter caps simultaneous
 * retries so a gallery full of failed thumbnails during a backend scan
 * doesn't multiply request volume against an already-saturated
 * ConnectionLimiter (which 503s when full — and 503s are themselves load
 * failures the helper would otherwise retry). For the default (impatient)
 * callers a retry that would exceed the cap is skipped (counted as exhausted);
 * patient callers (maxElapsedMs set) instead WAIT for a slot, because for them
 * "give up" means a tile that never shows its image.
 *
 * PATIENT CALLERS (maxElapsedMs): a thumbnail 202 means "still generating",
 * which the browser surfaces as a plain load error, so a first-paint failure
 * says nothing about the file. Patient callers therefore keep trying until the
 * wall-clock budget runs out: the delay ladder settles at maxDelayMs, saturated
 * and off-screen cases are deferred (no request issued, no attempt consumed) so
 * a tile scrolled out of the virtualized chunker resumes when it scrolls back
 * instead of staying blank forever.
 *
 * @param {HTMLImageElement|HTMLVideoElement} el - element with a .src to retry
 * @param {string} url - the original src
 * @param {object} [opts]
 * @param {number} [opts.maxRetries=2] - ladder attempts before the long-cadence phase
 * @param {number} [opts.baseDelayMs=400] - initial backoff; doubled each retry (capped)
 * @param {number} [opts.maxDelayMs=3000] - ceiling on the backoff step
 * @param {number|null} [opts.maxElapsedMs=null] - keep retrying until this much
 *   wall-clock time has passed since the first failure (null = stop after
 *   maxRetries, i.e. the historical behavior)
 * @param {function(): void} [opts.onGiveUp] - called when retries are exhausted
 * @returns {function} disposer that cancels pending retries and removes the listener
 */
// Shared in-flight retry cap. Bounds total concurrent image-retry requests
// across the whole app so a mass thumbnail failure during a scan doesn't
// generate O(tiles × maxRetries) requests against the backend's
// ConnectionLimiter. 8 is well under the default max_concurrent (50),
// leaving headroom for normal traffic.
const MAX_INFLIGHT_RETRIES = 8;
let _inflightRetries = 0;

export function attachImageRetry(el, url, { maxRetries = 2, baseDelayMs = 400, maxDelayMs = 3000, maxElapsedMs = null, onGiveUp } = {}) {
    // Idempotency: tear down any prior attachment on this element before
    // installing a new one. This prevents listener/closure accumulation on
    // reused elements (the modal's single imgEl, reader imgs) and cancels
    // any pending retry timer from a previous URL so it can't fire and
    // overwrite the new src with a stale URL.
    const prev = el.__imageRetryDispose;
    if (typeof prev === 'function') prev();

    // "Patient" = has a wall-clock budget, so exhaustion is time-based rather
    // than count-based and saturation/off-screen are deferrals, not give-ups.
    const patient = maxElapsedMs !== null;
    const startedAt = Date.now();
    let attempt = 0;
    let defers = 0;
    let timer = null;
    let cancelled = false;
    let countedInflight = false;

    const budgetOver = () => patient && (Date.now() - startedAt) >= maxElapsedMs;

    const releaseSlot = () => {
        if (countedInflight) { _inflightRetries--; countedInflight = false; }
    };

    // Only ever ONE pending timer per attachment. A fresh load failure while
    // a wait is already armed means we re-decide from scratch, so the armed
    // timer is cancelled (and its reserved slot returned) instead of being
    // orphaned — an orphan would fire a second reload and, with a single
    // `countedInflight` flag, permanently leak an in-flight slot and stall
    // every patient retry in the app.
    const cancelPending = () => {
        if (timer) { clearTimeout(timer); timer = null; releaseSlot(); }
    };

    const giveUp = () => {
        if (typeof onGiveUp === 'function') onGiveUp();
    };

    // Force a reload: clearing src first ensures the subsequent re-assignment
    // actually changes the value (re-assigning an identical src is a browser
    // no-op and would neither refetch nor retrigger error). Works for every
    // scheme — http(s) (fresh network fetch), blob:/data: (re-decode).
    const doReload = () => {
        el.src = '';
        el.src = url;
    };

    // Pure wait: re-evaluate everything (budget, ladder, gate, visibility)
    // without issuing a request or consuming an attempt. Deferrals back off on
    // their own ladder (reset whenever a real retry is scheduled) — with a
    // fixed baseDelayMs every saturated or off-screen patient tile woke twice a
    // second for the whole budget, which on a cold cache means hundreds of
    // timer wakeups per second that only ever run an isConnected check.
    const defer = () => {
        if (cancelled) return;
        cancelPending();
        if (budgetOver()) return giveUp();
        const delay = Math.min(baseDelayMs * (1 << Math.min(defers, 6)), maxDelayMs);
        defers++;
        timer = setTimeout(fail, delay);
    };

    const retry = (delayMs) => {
        if (cancelled) return;
        cancelPending();
        if (budgetOver()) return giveUp();
        // Reaching this point means the gate was free and the element is in
        // the DOM, so we are making progress — restart the deferral ladder.
        defers = 0;
        // Reserve the in-flight slot for the whole wait, mirroring the
        // historical behavior: the point is to bound concurrent retry
        // requests, and the slot is released the moment we act.
        _inflightRetries++;
        countedInflight = true;
        timer = setTimeout(() => {
            timer = null;
            releaseSlot();
            if (cancelled) return;
            if (!el.isConnected) {
                // Node detached by the virtualized chunker (or the tab is
                // gone): requesting now would be wasted, giving up would be
                // permanent — wait for it to come back into the DOM.
                if (patient) return defer();
                return;
            }
            doReload();
        }, delayMs);
    };

    const fail = () => {
        if (cancelled) return;
        if (!el.isConnected) {
            if (patient) return defer();
            return;
        }
        if (attempt >= maxRetries && (!patient || budgetOver())) return giveUp();
        if (_inflightRetries >= MAX_INFLIGHT_RETRIES) {
            // Saturated: impatient callers surrender (unchanged), patient
            // callers queue behind the gate instead of losing the tile.
            if (patient) return defer();
            return giveUp();
        }
        attempt++;
        // step capped at 6 so the shift can't run away before maxDelayMs clamps it
        const step = Math.min(patient && attempt > maxRetries ? 6 : attempt, 6);
        const delay = Math.min(baseDelayMs * (1 << (step - 1)), maxDelayMs);
        retry(delay);
    };

    const dispose = () => {
        if (cancelled) return;
        cancelled = true;
        if (timer) { clearTimeout(timer); timer = null; }
        releaseSlot();
        el.removeEventListener('error', fail);
        if (el.__imageRetryDispose === dispose) delete el.__imageRetryDispose;
    };
    el.__imageRetryDispose = dispose;

    el.addEventListener('error', fail, { once: false });

    return dispose;
}

/**
 * Returns a safely re-serializable http(s) URL for use in an href, or null
 * when the value is not a web URL.
 *
 * HTML-escaping a value is NOT enough to put it in href: "javascript:alert(1)"
 * survives escaping untouched and becomes an executable link. Anything
 * server/metadata-sourced (a series sidecar's Source field, for instance) must
 * be scheme-checked first. Round-tripping through URL() additionally normalizes
 * away control characters and whitespace tricks.
 */
export function safeExternalUrl(value) {
    if (!value) return null;
    try {
        const u = new URL(String(value), window.location.origin);
        if (u.protocol === 'http:' || u.protocol === 'https:') return u.href;
    } catch {
        // not a URL at all
    }
    return null;
}
