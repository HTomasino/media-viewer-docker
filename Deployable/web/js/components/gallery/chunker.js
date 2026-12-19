/**
 * VirtualizedChunker - Unified pagination and virtualization
 * Uses viewport-based IntersectionObserver for maximum compatibility
 */

export class VirtualizedChunker {
    constructor(container, options = {}) {
        this.container = container;
        this.options = {
            chunkSize: options.chunkSize || 50,
            viewportMargin: options.viewportMargin || '300px',
        };

        this.items = [];
        this.renderedCount = 0;
        this.paginationObserver = null;
        this.visibilityObserver = null;
        this.onItemRender = options.onItemRender || (() => {});
        this.onItemEnterViewport = options.onItemEnterViewport || null;
        this.onItemLeaveViewport = options.onItemLeaveViewport || null;
        this.onSentinelVisible = options.onSentinelVisible || (() => {});
        // Called when the sentinel is visible but every loaded item has been
        // rendered - in server-paginated mode the app uses this to fetch the
        // next page. No-op default keeps legacy behavior unchanged.
        this.onItemsExhausted = options.onItemsExhausted || null;
        this.isLoadingChunk = false;

        // Observers are created once for the chunker's lifetime. init() used
        // to build two fresh IntersectionObservers per call, and Gallery
        // .render() calls reset()+init() on every render — the old observers
        // (never disconnected) kept observed detached nodes reachable.
        this.setupObservers();
    }

    // Idempotent: the observers are created once in the constructor and live
    // for the chunker's lifetime, so re-init after reset() is a no-op.
    init() {
    }

    setupObservers() {
        // Pagination observer - triggers when sentinel enters viewport
        this.paginationObserver = new IntersectionObserver((entries) => {
            const entry = entries[0];
            if (entry.isIntersecting && !this.isLoadingChunk) {
                if (this.renderedCount >= this.items.length) {
                    // Nothing left to render locally - ask the app whether
                    // the server can produce more.
                    if (this.onItemsExhausted) this.onItemsExhausted();
                    return;
                }

                // Set the re-entrance guard SYNCHRONOUSLY, before scheduling the
                // rAF. Previously this was set inside the rAF callback, so a
                // second observer fire (e.g. a rapid scroll past the sentinel)
                // could pass the !isLoadingChunk check and schedule a second
                // rAF that rendered the same chunk twice. Setting it here
                // blocks any concurrent callback until the rAF resets it.
                this.isLoadingChunk = true;
                requestAnimationFrame(() => {
                    this.renderChunk();
                    this.onSentinelVisible();
                    this.isLoadingChunk = false;
                });
            }
        }, { rootMargin: '200px' });

        // Visibility observer - tracks items entering/leaving viewport
        this.visibilityObserver = new IntersectionObserver((entries) => {
            entries.forEach((entry) => {
                const el = entry.target;
                
                if (entry.isIntersecting) {
                    // Item entered viewport - load it
                    if (this.onItemEnterViewport) {
                        this.onItemEnterViewport(el);
                    }
                } else {
                    // Item left viewport - unload it
                    if (this.onItemLeaveViewport) {
                        this.onItemLeaveViewport(el);
                    }
                }
            });
        }, { rootMargin: this.options.viewportMargin });
    }

    setItems(items) {
        this.items = items;
        this.renderedCount = 0;
    }

    /**
     * Extend the item list with newly loaded items (server pagination)
     * without resetting the rendered cursor. When the list was exhausted the
     * sentinel had been removed - re-add it so scrolling can continue into
     * the fresh items. The caller follows up with renderChunk() to paint the
     * next chunk.
     */
    appendItems(newItems) {
        if (!newItems || !newItems.length) return;
        const wasExhausted = this.renderedCount >= this.items.length;
        this.items = this.items.concat(newItems);
        if (wasExhausted && this.renderedCount < this.items.length) {
            const existing = document.getElementById('scroll-sentinel');
            if (existing) {
                this.paginationObserver.unobserve(existing);
                existing.remove();
            }
            const sentinel = document.createElement('div');
            sentinel.id = 'scroll-sentinel';
            sentinel.style.cssText = 'height: 100px; width: 100%;';
            this.container.appendChild(sentinel);
            this.paginationObserver.observe(sentinel);
        }
    }

    renderChunk() {
        // The render cursor is "how many items have been handed to
        // onItemRender", NOT a page counter. The server-paginated append path
        // (app.js _loadNextServerPage) calls appendItems() then renderChunk()
        // directly, and the pagination observer does NOT advance a page
        // counter when the locally-loaded list is exhausted — it asks the app
        // for another page and returns. A page counter therefore stayed put
        // and re-rendered the first page on every append (items 0..49 again,
        // page 2 never appearing). renderedCount is advanced to endIndex
        // rather than += rendered elements, so a chunk whose items all produce
        // no element still makes progress and rechunkAtOffset() cannot spin.
        const startIndex = this.renderedCount;
        const endIndex = Math.min(startIndex + this.options.chunkSize, this.items.length);

        if (startIndex >= this.items.length) return;

        // Remove old sentinel
        const oldSentinel = document.getElementById('scroll-sentinel');
        if (oldSentinel) {
            this.paginationObserver.unobserve(oldSentinel);
            oldSentinel.remove();
        }

        const fragment = document.createDocumentFragment();
        for (let i = startIndex; i < endIndex; i++) {
            const item = this.items[i];
            const el = this.onItemRender(item, i);
            if (el) {
                el.dataset.index = i;
                this.visibilityObserver.observe(el);
                fragment.appendChild(el);
            }
        }

        this.container.appendChild(fragment);
        this.renderedCount = endIndex;

        // Add new sentinel. In server-paginated mode items.length always
        // equals exactly what the server has already sent (one page == one
        // chunk), so `endIndex < this.items.length` never holds and the
        // observer would have nothing to watch — scrolling to the bottom
        // could never fire onItemsExhausted and the gallery would freeze at
        // the first page. Keep a sentinel whenever an exhaustion hook exists;
        // the app's hasMoreServer()/in-flight-promise guards make the
        // already-at-total case a cheap no-op.
        if (endIndex < this.items.length || this.onItemsExhausted) {
            const sentinel = document.createElement('div');
            sentinel.id = 'scroll-sentinel';
            sentinel.style.cssText = 'height: 100px; width: 100%;';
            this.container.appendChild(sentinel);
            this.paginationObserver.observe(sentinel);
        }
    }

    destroy() {
        this.paginationObserver?.disconnect();
        this.visibilityObserver?.disconnect();
    }

    /**
     * Materialize chunks so the scrolling container is tall enough for
     * scrollTop = y to land at the given offset. Renders pages until
     * scrollHeight exceeds y + viewport + margin. Robust to variable
     * row heights — no rowHeight guessing needed.
     */
    rechunkAtOffset(y) {
        if (!this.items?.length) return;
        const margin = 800;
        const target = y + (window.innerHeight || 0) + margin;
        while (this.renderedCount < this.items.length && this.container.scrollHeight < target) {
            this.renderChunk();
        }
    }

    reset() {
        this.renderedCount = 0;
        this.isLoadingChunk = false;
        this.container.innerHTML = '';
    }
}
