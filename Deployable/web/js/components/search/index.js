/**
 * GlobalSearch — search-bar tag autocomplete (paheal parity).
 *
 * Behavioral model replicated from rule34.paheal.net's `.autocomplete_tags`:
 *  - The input holds SPACE-SEPARATED tokens; results = AND of all tokens.
 *  - Completion targets the word at the caret only (other tokens untouched);
 *    re-completes on caret movement.
 *  - Suggestions are TAGS with usage counts, prefix-matched
 *    case-insensitively, ordered count-desc.
 *  - Accept (mousedown/touchstart, Enter, ArrowRight when highlighted)
 *    replaces the typed fragment with the canonical tag + a trailing space;
 *    no navigation, no submit.
 *  - Enter with no selection applies the search to the grid; Up/Down move a
 *    clamped selection; Escape/blur hide the dropdown.
 *  - A leading '-' (negation token) is stripped before fetching and restored
 *    on insertion.
 *  - 250ms debounce + stale-response guard + mousedown-not-click.
 */
import { apiService } from '../../services/service-registry.js';
import { galleryState } from '../../core/core-registry.js';

const DEBOUNCE_MS = 250;
const MAX_DISPLAY = 100;

export class GlobalSearch {
    constructor(inputEl) {
        this.input = inputEl;
        this.completions = [];
        this.selected = -1;
        this._debounceTimer = null;
        this._pendingFetch = false;
        this._list = document.createElement('ul');
        this._list.className = 'autocomplete_completions';
        this._list.setAttribute('role', 'listbox');
        this._list.style.display = 'none';
        this.input.setAttribute('autocomplete', 'off');
        this.input.setAttribute('spellcheck', 'off');
        this.input.setAttribute('role', 'combobox');
        this.input.setAttribute('aria-expanded', 'false');
        this.input.insertAdjacentElement('afterend', this._list);

        this.input.addEventListener('input', () => this._update());
        this.input.addEventListener('focus', () => this._update());
        // Caret movement re-completes the word under the caret (paheal uses
        // document selectionchange; the input event doesn't fire for arrows).
        document.addEventListener('selectionchange', () => {
            if (document.activeElement === this.input) this._update();
        });
        this.input.addEventListener('keydown', (e) => this._onKey(e));
        this.input.addEventListener('blur', () => this._hide());
    }

    // The token under the caret: text between the last space before the
    // caret and the caret itself.
    _currentWord() {
        const pos = this.input.selectionStart ?? this.input.value.length;
        const before = this.input.value.slice(0, pos);
        const start = before.lastIndexOf(' ') + 1;
        return { word: before.slice(start), start, end: pos };
    }

    _update() {
        clearTimeout(this._debounceTimer);
        const { word } = this._currentWord();
        // Empty word or a bare negation prefix has nothing to complete.
        if (!word || word === '-') {
            this._hide();
            return;
        }
        // Stale-response guard: if the user is already arrow-navigating a
        // rendered list, don't clobber their selection with an old response.
        if (this.selected !== -1) return;
        this._debounceTimer = setTimeout(async () => {
            const negated = word.startsWith('-');
            const q = negated ? word.slice(1) : word;
            if (!q) { this._hide(); return; }
            const section = encodeURIComponent(galleryState.section || '');
            try {
                const resp = await apiService.fetchWithTimeout(
                    `/api/tags/autocomplete?q=${encodeURIComponent(q)}&section=${section}&limit=100`);
                if (!resp.ok) { this._hide(); return; }
                const body = await resp.json();
                this.completions = body.suggestions || [];
                this._render(negated);
            } catch { /* offline — dropdown just stays hidden */ }
        }, DEBOUNCE_MS);
    }

    _render(negated) {
        this._list.innerHTML = '';
        this.completions = this.completions.slice(0, MAX_DISPLAY);
        this.completions.forEach((s, i) => {
            const li = document.createElement('li');
            li.setAttribute('role', 'option');
            li.id = `tag-complete-${i}`;
            li.textContent = `${s.tag} (${s.count})`;
            // mousedown/touchstart, not click — blur would remove the list
            // before click fires (paheal does the same).
            const accept = (e) => { e.preventDefault(); this._accept(i, negated); };
            li.addEventListener('mousedown', accept);
            li.addEventListener('touchstart', accept, { passive: false });
            li.addEventListener('mousemove', () => { this.selected = i; this._highlight(); });
            this._list.appendChild(li);
        });
        if (!this.completions.length) { this._hide(); return; }
        this.selected = -1;
        // Position under the input: min-width = input width (paheal layout).
        const rect = this.input.getBoundingClientRect();
        this._list.style.left = `${window.scrollX + rect.left}px`;
        this._list.style.top = `${window.scrollY + rect.bottom}px`;
        this._list.style.minWidth = `${rect.width}px`;
        this._list.style.display = 'block';
        this.input.setAttribute('aria-expanded', 'true');
    }

    _highlight() {
        [...this._list.children].forEach((el, i) => el.classList.toggle('selected', i === this.selected));
        if (this.selected >= 0) {
            this.input.setAttribute('aria-activedescendant', `tag-complete-${this.selected}`);
        } else {
            this.input.removeAttribute('aria-activedescendant');
        }
    }

    _onKey(e) {
        const count = this._list.style.display === 'none' ? 0 : this.completions.length;
        if (e.key === 'ArrowDown') {
            if (!count) return;
            e.preventDefault();
            this.selected = Math.min(this.selected + 1, count - 1);
            this._highlight();
        } else if (e.key === 'ArrowUp') {
            if (!count) return;
            e.preventDefault();
            this.selected = Math.max(this.selected - 1, -1);
            this._highlight();
        } else if (e.key === 'ArrowRight') {
            // ArrowRight accepts the highlighted completion (paheal parity).
            if (this.selected >= 0) {
                e.preventDefault();
                this._accept(this.selected, this._currentWord().word.startsWith('-'));
            }
        } else if (e.key === 'Enter') {
            if (this.selected >= 0) {
                e.preventDefault();
                this._accept(this.selected, this._currentWord().word.startsWith('-'));
                return;
            }
            // No selection: apply the tokenized search to the grid (paheal's
            // form submit equivalent). The app wires Enter → handleSearch.
        } else if (e.key === 'Escape') {
            this._hide();
        }
    }

    // _accept replaces the word at the caret with the canonical tag (case-
    // corrected, '-' negation preserved) and appends a trailing space.
    _accept(i, negated) {
        const tag = this.completions[i]?.tag;
        if (!tag) return;
        const { start, end } = this._currentWord();
        const v = this.input.value;
        const newWord = (negated ? '-' : '') + tag;
        // If the next char is already a space, don't double up.
        const tail = v[end] === ' ' ? '' : ' ';
        this.input.value = v.slice(0, start) + newWord + tail + v.slice(end);
        const caret = start + newWord.length + tail.length;
        this.input.setSelectionRange(caret, caret);
        this._hide();
        // Apply the completed token set to the grid immediately (paheal
        // submits the form; our equivalent is the live grid filter).
        this.input.dispatchEvent(new Event('input', { bubbles: true }));
    }

    _hide() {
        this._list.style.display = 'none';
        this.input.setAttribute('aria-expanded', 'false');
        this.input.removeAttribute('aria-activedescendant');
        this.completions = [];
        this.selected = -1;
    }
}