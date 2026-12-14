/* SPDX-License-Identifier: MIT */

/**
 * GoPDS Client Application
 */
// Separator for the multi-author box. Semicolon, not comma: reversed names
// ("Clarke, Arthur C.") make a comma ambiguous.
const AUTHOR_SEPARATOR = ';';

const FIELDS = [
    { key: 'title', label: 'Title', type: 'input' },
    { key: 'author', label: 'Author(s) (semicolon-separated)', type: 'input' },
    { key: 'language', label: 'Language', type: 'input' },
    { key: 'identifier', label: 'Identifier (ISBN/ID)', type: 'input' },
    { key: 'publisher', label: 'Publisher', type: 'input' },
    { key: 'date', label: 'Publication Date', type: 'input' },
    { key: 'series', label: 'Series', type: 'input' },
    { key: 'series_index', label: 'Series Index', type: 'input' },
    { key: 'subjects', label: 'Subjects (comma-separated)', type: 'input' },
    { key: 'description', label: 'Description', type: 'textarea' }
];

// Self-contained placeholder for books with no cover art. Inlined as a data
// URI so the grid never depends on a third-party image host being reachable.
const COVER_PLACEHOLDER = 'data:image/svg+xml;charset=UTF-8,' + encodeURIComponent(
    '<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 200 300">' +
    '<rect width="200" height="300" fill="#212c36"/>' +
    '<rect x="0.5" y="0.5" width="199" height="299" fill="none" stroke="#2f3d49"/>' +
    '<path d="M100 118a20 20 0 1 1 0 40 20 20 0 0 1 0-40zm0 8a12 12 0 1 0 0 24 12 12 0 0 0 0-24z" fill="#3d4c5a"/>' +
    '<rect x="52" y="176" width="96" height="7" rx="3.5" fill="#3d4c5a"/>' +
    '<rect x="68" y="192" width="64" height="7" rx="3.5" fill="#33414e"/>' +
    '<text x="100" y="232" font-family="Segoe UI,Roboto,Helvetica,Arial,sans-serif" ' +
    'font-size="13" fill="#6b7d8c" text-anchor="middle">No Cover</text></svg>'
);

// Trailing "Series Name Book 3" marker used to group a series in the grid.
const SERIES_NAMED_RE = /\s*[\(\[]\s*([^)\]]*?)[,\s]+(?:#|book\s*|vol\.?\s*|part\s*)\s*(\d+(?:\.\d+)?)\s*[\)\]]\s*$/i;

const App = {
    COVER_PLACEHOLDER,
    groupSeries: true,
    expandedSeries: {},
    allBooks: [],
    filteredBooks: [],
    currentIndex: 0,
    itemsPerPage: 50,
    modalBookId: null,
    infoModalBookId: null,
    email: { enabled: false, from: '', domains: [] },
    emailModalBookId: null,
    coverModalBookId: null,
    openLibraryResults: [],
    selectedOpenLibrary: null,
    coverCandidatesByKey: {},
    rebuildPollTimer: null,
    lastRebuildCompletedAt: '',
    coverVersion: {},
    filterAuthor: '__all',
    filterCategory: '__all',
    filterSubcategory: '__all',
    reviewItems: [],
    returnToReview: false,
    reviewPage: 1,
    reviewTotal: 0,
    reviewFlag: '',
    enrichPollTimer: null,
    auth: {
        authenticated: false,
        username: ''
    },

    ui: {
        library: document.getElementById('library'),
        search: document.getElementById('search'),
        authorFilter: document.getElementById('author-filter'),
        categoryFilter: document.getElementById('category-filter'),
        subcategoryFilter: document.getElementById('subcategory-filter'),
        rescanBtn: document.getElementById('rescan-btn'),
        rebuildBtn: document.getElementById('rebuild-btn'),
        rebuildStatus: document.getElementById('rebuild-status'),
        authBtn: document.getElementById('auth-btn'),
        authStatus: document.getElementById('auth-status'),
        reviewBtn: document.getElementById('review-btn'),
        rateBanner: document.getElementById('rate-limit-banner'),
        repairBanner: document.getElementById('repair-banner'),
        groupSeriesToggle: document.getElementById('group-series')
    },

    async init() {
        this.createModal();
        this.createInfoModal();
        this.createEmailModal();
        this.createCoverModal();
        this.createReviewModal();
        this.bindEvents();
        await this.syncAuthStatus();
        await this.syncEmailStatus();
        await this.fetchLibrary();
        await this.syncRebuildStatus();
    },

    createModal() {
        const modal = document.createElement('div');
        modal.id = 'editor-modal';
        modal.className = 'modal hidden';

        const fieldRows = FIELDS.map((f) => {
            const input = f.type === 'textarea'
                ? `<textarea data-field="${f.key}"></textarea>`
                : `<input data-field="${f.key}">`;
            return `
                <div class="field-row" data-field-row="${f.key}">
                    <label class="field-label">${f.label}</label>
                    <div class="field-local">${input}</div>
                    <div class="field-remote" data-remote="${f.key}">-</div>
                    <button type="button" class="field-apply" data-apply-field="${f.key}">Use</button>
                </div>
            `;
        }).join('');

        modal.innerHTML = `
            <div class="modal-backdrop" data-close-modal="1"></div>
            <div class="modal-dialog" role="dialog" aria-modal="true" aria-label="Edit EPUB metadata">
                <div class="modal-header">
                    <h2>Edit EPUB Metadata</h2>
                    <button type="button" id="modal-close" class="modal-close" aria-label="Close">&times;</button>
                </div>
                <div class="modal-book" id="modal-book"></div>

                <div class="ol-controls">
                    <input id="ol-query" placeholder="Search Open Library (title + author)...">
                    <button type="button" id="ol-fetch">Fetch Open Library</button>
                </div>
                <div class="edit-status" id="ol-status"></div>
                <div id="ol-results" class="ol-results"></div>

                <form id="modal-edit-form" class="modal-form">
                    <div class="field-table-header">
                        <span>Field</span>
                        <span>Local EPUB Value</span>
                        <span>Open Library Value</span>
                        <span>Apply</span>
                    </div>
                    <div class="field-table-body">${fieldRows}</div>
                    <div class="series-tools">
                        <button type="button" id="series-find" title="Look this book up on Wikidata and tag the other books of its series">Find Series Books</button>
                        <button type="button" id="series-author-shelf" title="List every book by this author, unnumbered, so you can name the series and pick its volumes yourself">Define Series by Hand</button>
                        <button type="button" id="series-cleanup" title="Fix titles, authors and series numbering for every book in this series, checked against Wikidata">Clean Up Series</button>
                        <div class="edit-status" id="series-status"></div>
                    </div>
                    <div id="series-results" class="series-results"></div>
                    <div class="modal-actions">
                        <button type="submit" id="modal-save">Save All Fields to EPUB</button>
                        <div class="edit-status" id="modal-status"></div>
                    </div>
                </form>
            </div>
        `;

        document.body.appendChild(modal);

        this.ui.modal = modal;
        this.ui.modalClose = modal.querySelector('#modal-close');
        this.ui.modalBook = modal.querySelector('#modal-book');
        this.ui.modalForm = modal.querySelector('#modal-edit-form');
        this.ui.modalSave = modal.querySelector('#modal-save');
        this.ui.modalStatus = modal.querySelector('#modal-status');
        this.ui.olQuery = modal.querySelector('#ol-query');
        this.ui.olFetch = modal.querySelector('#ol-fetch');
        this.ui.olStatus = modal.querySelector('#ol-status');
        this.ui.olResults = modal.querySelector('#ol-results');
        this.ui.seriesFind = modal.querySelector('#series-find');
        this.ui.seriesAuthorShelf = modal.querySelector('#series-author-shelf');
        this.ui.seriesCleanup = modal.querySelector('#series-cleanup');
        this.ui.seriesStatus = modal.querySelector('#series-status');
        this.ui.seriesResults = modal.querySelector('#series-results');
        this.ui.fieldInputs = {};
        FIELDS.forEach((f) => {
            this.ui.fieldInputs[f.key] = modal.querySelector(`[data-field="${f.key}"]`);
        });
    },

    bindEvents() {
        this.ui.search.addEventListener('input', (e) => this.handleSearch(e));
        this.ui.authorFilter.addEventListener('change', (e) => this.handleAuthorFilterChange(e));
        this.ui.categoryFilter.addEventListener('change', (e) => this.handleCategoryFilterChange(e));
        this.ui.subcategoryFilter.addEventListener('change', (e) => this.handleSubcategoryFilterChange(e));
        window.addEventListener('scroll', () => this.handleScroll());
        this.ui.rescanBtn.addEventListener('click', () => this.handleRescanClick());
        this.ui.rebuildBtn.addEventListener('click', () => this.handleRebuildClick());
        this.ui.authBtn.addEventListener('click', () => this.handleAuthClick());
        this.ui.reviewBtn.addEventListener('click', () => this.openReviewModal());
        this.ui.groupSeriesToggle.addEventListener('change', (e) => {
            this.groupSeries = e.target.checked;
            this.expandedSeries = {};
            this.render(true);
        });

        this.ui.library.addEventListener('click', (e) => this.handleLibraryClick(e));

        this.ui.infoModal.addEventListener('click', (e) => {
            if (e.target.dataset.closeInfoModal === '1') {
                this.closeInfoModal();
            }
        });
        this.ui.infoModalClose.addEventListener('click', () => this.closeInfoModal());

        this.ui.emailModal.addEventListener('click', (e) => {
            if (e.target.dataset.closeEmailModal === '1') {
                this.closeEmailModal();
            }
        });
        this.ui.emailModalClose.addEventListener('click', () => this.closeEmailModal());
        this.ui.emailForm.addEventListener('submit', (e) => this.sendBookEmail(e));

        this.ui.modal.addEventListener('click', (e) => {
            if (e.target.dataset.closeModal === '1') {
                this.closeModal();
                return;
            }

            const applyBtn = e.target.closest('[data-apply-field]');
            if (applyBtn) {
                this.applyRemoteField(applyBtn.dataset.applyField);
                return;
            }

            const selectBtn = e.target.closest('[data-result-index]');
            if (selectBtn) {
                const idx = Number(selectBtn.dataset.resultIndex);
                this.selectOpenLibraryResult(idx);
                return;
            }

            const seriesApply = e.target.closest('[data-series-apply]');
            if (seriesApply) {
                this.applySeriesProposal(seriesApply.closest('.series-block'));
                return;
            }

            const cleanupApply = e.target.closest('[data-cleanup-apply]');
            if (cleanupApply) {
                this.applySeriesCleanup(cleanupApply.closest('.series-block'));
            }
        });
        this.ui.seriesFind.addEventListener('click', () => this.findSeriesBooks());
        this.ui.seriesAuthorShelf.addEventListener('click', () => this.findSeriesBooks({ authorShelf: true }));
        this.ui.seriesCleanup.addEventListener('click', () => this.findSeriesCleanup());

        this.ui.modalClose.addEventListener('click', () => this.closeModal());
        this.ui.modalForm.addEventListener('submit', (e) => this.handleMetadataSubmit(e));
        this.ui.olFetch.addEventListener('click', () => this.fetchOpenLibrary());
        this.ui.coverModalClose.addEventListener('click', () => this.closeCoverModal());
        this.ui.coverModal.addEventListener('click', (e) => {
            if (e.target.dataset.closeCoverModal === '1') {
                this.closeCoverModal();
            }
        });
        this.ui.coverModalApply.addEventListener('click', () => this.applyCoverSelection());
        this.ui.coverFetchOnline.addEventListener('click', () => this.fetchOnlineCoverCandidates());

        // Escape closes the topmost open dialog only. Chained else-if matters
        // here: closing an editor can reveal the review queue underneath, and
        // a second branch would immediately close that too.
        document.addEventListener('keydown', (e) => {
            if (e.key !== 'Escape') {
                return;
            }
            if (!this.ui.modal.classList.contains('hidden')) {
                this.closeModal();
            } else if (!this.ui.coverModal.classList.contains('hidden')) {
                this.closeCoverModal();
            } else if (!this.ui.infoModal.classList.contains('hidden')) {
                this.closeInfoModal();
            } else if (!this.ui.emailModal.classList.contains('hidden')) {
                this.closeEmailModal();
            } else if (this.ui.reviewModal && !this.ui.reviewModal.classList.contains('hidden')) {
                this.closeReviewModal();
            }
        });
    },

    createInfoModal() {
        const modal = document.createElement('div');
        modal.id = 'book-info-modal';
        modal.className = 'modal hidden';
        modal.innerHTML = `
            <div class="modal-backdrop" data-close-info-modal="1"></div>
            <div class="modal-dialog info-modal-dialog" role="dialog" aria-modal="true" aria-label="Book info">
                <div class="modal-header">
                    <h2>Book Info</h2>
                    <button type="button" id="info-modal-close" class="modal-close" aria-label="Close">&times;</button>
                </div>
                <div class="modal-book" id="info-modal-book"></div>
                <div class="info-grid" id="info-modal-fields"></div>
            </div>
        `;

        document.body.appendChild(modal);
        this.ui.infoModal = modal;
        this.ui.infoModalClose = modal.querySelector('#info-modal-close');
        this.ui.infoModalBook = modal.querySelector('#info-modal-book');
        this.ui.infoModalFields = modal.querySelector('#info-modal-fields');
    },

    createEmailModal() {
        const modal = document.createElement('div');
        modal.id = 'email-modal';
        modal.className = 'modal hidden';
        modal.innerHTML = `
            <div class="modal-backdrop" data-close-email-modal="1"></div>
            <div class="modal-dialog email-modal-dialog" role="dialog" aria-modal="true" aria-label="Email book">
                <div class="modal-header">
                    <h2>Email Book</h2>
                    <button type="button" id="email-modal-close" class="modal-close" aria-label="Close">&times;</button>
                </div>
                <div class="modal-book" id="email-modal-book"></div>
                <form id="email-form" class="email-form">
                    <label for="email-to">Send to Kindle address</label>
                    <input id="email-to" type="email" required autocomplete="email" placeholder="you@kindle.com">
                    <p class="email-hint" id="email-hint"></p>
                    <div class="modal-actions">
                        <button type="submit" id="email-send">Send</button>
                        <div class="edit-status" id="email-status" role="status"></div>
                    </div>
                </form>
            </div>
        `;

        document.body.appendChild(modal);
        this.ui.emailModal = modal;
        this.ui.emailModalClose = modal.querySelector('#email-modal-close');
        this.ui.emailModalBook = modal.querySelector('#email-modal-book');
        this.ui.emailForm = modal.querySelector('#email-form');
        this.ui.emailTo = modal.querySelector('#email-to');
        this.ui.emailHint = modal.querySelector('#email-hint');
        this.ui.emailSend = modal.querySelector('#email-send');
        this.ui.emailStatus = modal.querySelector('#email-status');
    },

    createCoverModal() {
        const modal = document.createElement('div');
        modal.id = 'cover-modal';
        modal.className = 'modal hidden';
        modal.innerHTML = `
            <div class="modal-backdrop" data-close-cover-modal="1"></div>
            <div class="modal-dialog cover-modal-dialog" role="dialog" aria-modal="true" aria-label="Change cover">
                <div class="modal-header">
                    <h2>Change Cover</h2>
                    <button type="button" id="cover-modal-close" class="modal-close" aria-label="Close">&times;</button>
                </div>
                <div class="modal-book" id="cover-modal-book"></div>
                <div class="cover-status" id="cover-modal-status">Loading cover candidates...</div>
                <div class="cover-online-actions">
                    <button type="button" id="cover-fetch-online">Find Online Covers</button>
                </div>
                <div class="cover-grid" id="cover-grid"></div>
                <label class="cover-write-flag">
                    <input type="checkbox" id="cover-write-epub">
                    Also write selected cover into EPUB file
                </label>
                <div class="modal-actions">
                    <button type="button" id="cover-apply">Apply Cover</button>
                </div>
            </div>
        `;

        document.body.appendChild(modal);
        this.ui.coverModal = modal;
        this.ui.coverModalClose = modal.querySelector('#cover-modal-close');
        this.ui.coverModalBook = modal.querySelector('#cover-modal-book');
        this.ui.coverModalStatus = modal.querySelector('#cover-modal-status');
        this.ui.coverFetchOnline = modal.querySelector('#cover-fetch-online');
        this.ui.coverGrid = modal.querySelector('#cover-grid');
        this.ui.coverWriteEPUB = modal.querySelector('#cover-write-epub');
        this.ui.coverModalApply = modal.querySelector('#cover-apply');
    },

    async fetchLibrary() {
        try {
            const response = await fetch('/api/books');
            if (!response.ok) {
                throw new Error(`Failed to load books (${response.status})`);
            }

            this.allBooks = await response.json();
            this.ui.search.placeholder = `Search ${this.allBooks.length} books...`;
            this.refreshBrowseFilters();
            this.applyFiltersAndRender();
        } catch (err) {
            this.ui.library.innerText = 'Error loading library. Check console.';
            console.error(err);
        }
    },

    async handleRebuildClick() {
        if (!this.auth.authenticated) {
            this.ui.rebuildStatus.textContent = 'Admin login required.';
            return;
        }

        const confirmed = window.confirm(
            'This will re-read every book from disk, rebuild the covers cache, and remove books whose files are gone. Review decisions and locks are kept. Continue?'
        );
        if (!confirmed) {
            return;
        }

        this.ui.rebuildStatus.textContent = 'Starting rebuild...';

        try {
            await this.startAdminScan('/api/admin/rebuild', 'Rebuild');
        } catch (err) {
            this.ui.rebuildStatus.textContent = `Rebuild failed: ${err.message}`;
            this.stopRebuildPolling();
            console.error(err);
        }
    },

    async handleRescanClick() {
        if (!this.auth.authenticated) {
            this.ui.rebuildStatus.textContent = 'Admin login required.';
            return;
        }

        this.ui.rebuildStatus.textContent = 'Starting rescan...';
        try {
            await this.startAdminScan('/api/admin/rescan', 'Rescan');
        } catch (err) {
            this.ui.rebuildStatus.textContent = `Rescan failed: ${err.message}`;
            this.stopRebuildPolling();
            console.error(err);
        }
    },

    async startAdminScan(endpoint, label) {
        const response = await fetch(endpoint, { method: 'POST' });
        if (!response.ok) {
            const msg = await response.text();
            throw new Error(msg || `${label} failed (${response.status})`);
        }
        const payload = await response.json();
        this.applyRebuildStatus(payload);
        this.startRebuildPolling();
    },

    // --- Repair of damage done by earlier releases -------------------------

    async syncRepairStatus() {
        if (!this.auth.authenticated) {
            return;
        }
        try {
            const response = await fetch('/api/admin/repair');
            if (!response.ok) {
                return;
            }
            const st = await response.json();
            this.repairStatus = st;
            this.renderRepairBanner(st);
            if (st.checking || st.applying) {
                this.startRepairPolling();
            } else {
                this.stopRepairPolling();
            }
        } catch (err) {
            console.error(err);
        }
    },

    startRepairPolling() {
        if (!this.repairPollTimer) {
            this.repairPollTimer = setInterval(() => this.syncRepairStatus(), 2000);
        }
    },

    stopRepairPolling() {
        if (this.repairPollTimer) {
            clearInterval(this.repairPollTimer);
            this.repairPollTimer = null;
        }
    },

    renderRepairBanner(st) {
        const el = this.ui.repairBanner;
        const books = st.books || [];
        const justFinished = this.repairRan && !st.applying;
        if (!st.applying && !justFinished && (st.needing || 0) === 0) {
            el.classList.add('hidden');
            el.innerHTML = '';
            return;
        }
        if (!st.applying && !justFinished && sessionStorage.getItem('gopds-repair-later') === String(st.needing)) {
            el.classList.add('hidden');
            return;
        }
        const plural = (n, one, many) => `${n} ${n === 1 ? one : many}`;
        const esc = (v) => this.escapeHTML(String(v));

        let body;
        if (st.applying) {
            body = `<p class="repair-progress">Repairing\u2026 ${st.done} of ${this.repairTotal || '?'} done.
                Please leave gopds running until this finishes.</p>`;
        } else if (justFinished) {
            const failed = books.filter((b) => b.error);
            body = `<p><strong>Repair finished.</strong> ${plural(st.repaired, 'book was', 'books were')} repaired${st.failed ? `, ${plural(st.failed, 'book', 'books')} could not be (listed below, unchanged)` : ''}.
                ${st.needing ? `${plural(st.needing, 'book still needs', 'books still need')} repair.` : 'No damage from earlier releases remains.'}</p>
                ${failed.length ? `<ul class="repair-list">${failed.map((b) => `<li>${esc(b.path)} — ${esc(b.error)}</li>`).join('')}</ul>` : ''}
                <div class="repair-actions"><button type="button" data-repair="close">Close</button></div>`;
        } else {
            const leftAlone = books.filter((b) => (b.repair.unrepaired || []).length);
            const rows = books.filter((b) => b.error || b.repair.mimetype || (b.repair.cover_refs || []).length
                || (b.repair.dropped_items || []).length || b.repair.epub2_properties)
                .map((b) => {
                    const r = b.repair;
                    const what = [];
                    if (r.mimetype) what.push('mimetype header');
                    if ((r.cover_refs || []).length) what.push('broken cover page');
                    if ((r.dropped_items || []).length) what.push('deleted image still listed');
                    if (r.epub2_properties) what.push('invalid EPUB 2 attribute');
                    return `<li>${esc(b.path)} <span class="repair-what">${what.join(', ')}</span>${b.error ? ` <span class="repair-error">${esc(b.error)}</span>` : ''}</li>`;
                }).join('');
            body = `
                <h2>Sorry — gopds damaged some of your EPUB files.</h2>
                <p>Every gopds release up to and including v0.1.0 had two bugs that changed EPUBs in ways it should not have.
                That was my mistake, I'm sorry, and I'd like to put it right — with your permission.</p>
                <ul class="repair-kinds">
                    <li><strong>${plural(st.mimetype, 'book has', 'books have')} a damaged <code>mimetype</code> header.</strong>
                        Each metadata or cover edit gopds made added a field the EPUB standard forbids there.
                        Most readers don't care; strict ones (and EPUBCheck) reject the file.</li>
                    ${st.cover_pages ? `<li><strong>${plural(st.cover_pages, 'book has', 'books have')} a broken cover page.</strong>
                        "Write cover to EPUB" deleted the old cover image and left the book's cover page pointing at it, so it shows a missing picture.</li>` : ''}
                    ${st.epub2_attributes ? `<li><strong>${plural(st.epub2_attributes, 'EPUB 2 book has', 'EPUB 2 books have')} an attribute that version does not allow</strong>, added by the same cover writer.</li>` : ''}
                </ul>
                <p>Your text, metadata and covers are all still there. The repair changes only what those bugs changed:
                it rewrites the <code>mimetype</code> header correctly, points broken cover pages at the cover gopds put in place,
                removes listings for the images it deleted, and drops the invalid attribute. Every other part of each file is copied byte for byte,
                and a file is only replaced if the result passes the same safety check as every gopds write.
                ${leftAlone.length ? `${plural(leftAlone.length, 'book also has', 'books also have')} broken images gopds can't show it caused; those are listed but left alone.` : ''}</p>
                <p><strong>Please back up your library before repairing.</strong> Both bugs are fixed in this release, and nothing has been changed yet.
                We also recommend checking your books with a validator such as
                <a href="https://www.w3.org/publishing/epubcheck/" target="_blank" rel="noopener">EPUBCheck</a> before and after;
                "Repairing damage from earlier releases" in the README explains how, and exactly what the repair does.</p>
                <details class="repair-details"><summary>Show the ${plural(st.needing, 'affected book', 'affected books')}</summary>
                    <ul class="repair-list">${rows}</ul>
                    ${leftAlone.length ? `<p>Left alone:</p><ul class="repair-list">${leftAlone.map((b) => `<li>${esc(b.path)} <span class="repair-what">${(b.repair.unrepaired || []).map(esc).join('; ')}</span></li>`).join('')}</ul>` : ''}
                </details>
                <div class="repair-actions">
                    <button type="button" class="repair-primary" data-repair="apply">Repair ${plural(st.needing, 'book', 'books')}</button>
                    <button type="button" data-repair="later">Not now</button>
                </div>`;
        }
        el.innerHTML = body;
        el.classList.remove('hidden');
        el.querySelectorAll('[data-repair]').forEach((btn) => {
            btn.addEventListener('click', () => this.onRepairAction(btn.dataset.repair, st));
        });
    },

    async onRepairAction(action, st) {
        if (action === 'later') {
            sessionStorage.setItem('gopds-repair-later', String(st.needing));
            this.ui.repairBanner.classList.add('hidden');
            return;
        }
        if (action === 'close') {
            this.repairRan = false;
            this.renderRepairBanner(this.repairStatus || st);
            return;
        }
        if (action !== 'apply') {
            return;
        }
        const ok = window.confirm(`Repair ${st.needing} EPUB file(s) in place?\n\nOnly the damage described will be changed, but please make sure you have a backup of your library first.`);
        if (!ok) {
            return;
        }
        try {
            const response = await fetch('/api/admin/repair/apply', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ confirm: true })
            });
            if (!response.ok) {
                window.alert(`Repair did not start: ${(await response.text()).trim()}`);
                return;
            }
            this.repairRan = true;
            this.repairTotal = st.needing;
            this.startRepairPolling();
            await this.syncRepairStatus();
        } catch (err) {
            console.error(err);
        }
    },

    async syncRebuildStatus() {
        if (!this.auth.authenticated) {
            this.stopRebuildPolling();
            this.ui.rebuildStatus.textContent = '';
            this.ui.rescanBtn.classList.add('hidden');
            this.ui.rebuildBtn.classList.add('hidden');
            return;
        }

        try {
            const response = await fetch('/api/admin/rebuild/status');
            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                return;
            }
            const status = await response.json();
            this.applyRebuildStatus(status);
            if (status.running) {
                this.startRebuildPolling();
            }
        } catch (err) {
            console.error(err);
        }
    },

    async syncAuthStatus() {
        try {
            const response = await fetch('/api/auth/status');
            if (!response.ok) {
                this.auth = { authenticated: false, username: '' };
            } else {
                const payload = await response.json();
                this.auth = {
                    authenticated: Boolean(payload.authenticated),
                    username: payload.username || ''
                };
            }
        } catch (err) {
            console.error(err);
            this.auth = { authenticated: false, username: '' };
        }

        this.renderAuthState();
        this.render(true);
    },

    renderAuthState() {
        if (this.auth.authenticated) {
            this.ui.authBtn.textContent = 'Logout';
            this.ui.authStatus.textContent = `Logged in as ${this.auth.username || 'admin'}.`;
            this.ui.rescanBtn.classList.remove('hidden');
            this.ui.rebuildBtn.classList.remove('hidden');
            this.ui.reviewBtn.classList.remove('hidden');
            this.syncRepairStatus();
            return;
        }
        this.stopRepairPolling();
        this.ui.repairBanner.classList.add('hidden');
        this.ui.authBtn.textContent = 'Admin Login';
        this.ui.authStatus.textContent = 'Read-only mode.';
        this.ui.rescanBtn.classList.add('hidden');
        this.ui.rebuildBtn.classList.add('hidden');
        this.ui.reviewBtn.classList.add('hidden');
        this.ui.rebuildStatus.textContent = '';
    },

    async handleAuthClick() {
        if (this.auth.authenticated) {
            try {
                await fetch('/api/auth/logout', { method: 'POST' });
            } catch (err) {
                console.error(err);
            }
            await this.syncAuthStatus();
            return;
        }

        const usernameInput = window.prompt('Username', 'admin');
        if (usernameInput === null) {
            return;
        }
        const passwordInput = window.prompt('Password');
        if (passwordInput === null) {
            return;
        }

        this.ui.authStatus.textContent = 'Signing in...';
        try {
            const response = await fetch('/api/auth/login', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    username: usernameInput.trim() || 'admin',
                    password: passwordInput
                })
            });
            if (!response.ok) {
                const msg = await response.text();
                throw new Error(msg || `Login failed (${response.status})`);
            }
            await this.syncAuthStatus();
        } catch (err) {
            this.ui.authStatus.textContent = `Login failed: ${err.message}`;
            console.error(err);
        }
    },

    startRebuildPolling() {
        if (this.rebuildPollTimer) {
            return;
        }
        this.rebuildPollTimer = window.setInterval(() => {
            this.syncRebuildStatus();
        }, 2000);
    },

    stopRebuildPolling() {
        if (!this.rebuildPollTimer) {
            return;
        }
        window.clearInterval(this.rebuildPollTimer);
        this.rebuildPollTimer = null;
    },

    applyRebuildStatus(status) {
        if (!status || typeof status !== 'object') {
            return;
        }

        const startedAt = status.started_at ? new Date(status.started_at) : null;
        if (status.running) {
            this.ui.rescanBtn.disabled = true;
            this.ui.rebuildBtn.disabled = true;
            const elapsed = startedAt ? Math.max(0, Math.floor((Date.now() - startedAt.getTime()) / 1000)) : null;
            const elapsedText = elapsed === null ? '' : ` (${elapsed}s elapsed)`;
            this.ui.rebuildStatus.textContent = `${status.message || 'Rebuild running...'}${elapsedText}`;
            return;
        }

        this.ui.rescanBtn.disabled = false;
        this.ui.rebuildBtn.disabled = false;
        this.stopRebuildPolling();

        if (status.phase === 'failed') {
            this.ui.rebuildStatus.textContent = status.error || status.message || 'Rebuild failed.';
            return;
        }

        if (status.phase === 'complete') {
            const completedAt = status.completed_at || '';
            if (completedAt && completedAt !== this.lastRebuildCompletedAt) {
                this.lastRebuildCompletedAt = completedAt;
                this.ui.search.value = '';
                this.fetchLibrary();
            }
            this.ui.rebuildStatus.textContent = status.message || `Rebuild complete. ${status.count || 0} books indexed.`;
            return;
        }

        this.ui.rebuildStatus.textContent = status.message || '';
    },

    handleSearch(e) {
        this.applyFiltersAndRender();
    },

    handleAuthorFilterChange(e) {
        this.filterAuthor = e.target.value || '__all';
        this.applyFiltersAndRender();
    },

    handleCategoryFilterChange(e) {
        this.filterCategory = e.target.value || '__all';
        this.filterSubcategory = '__all';
        this.refreshSubcategoryFilter();
        this.applyFiltersAndRender();
    },

    handleSubcategoryFilterChange(e) {
        this.filterSubcategory = e.target.value || '__all';
        this.applyFiltersAndRender();
    },

    refreshBrowseFilters() {
        this.refreshAuthorFilter();
        this.refreshCategoryFilter();
        this.refreshSubcategoryFilter();
    },

    refreshAuthorFilter() {
        const authors = Array.from(
            new Set(
                this.allBooks
                    .map((b) => (b.author || '').trim())
                    .filter(Boolean)
            )
        ).sort((a, b) => a.localeCompare(b, undefined, { sensitivity: 'base' }));

        const hadUnknown = this.allBooks.some((b) => !(b.author || '').trim());
        const selected = this.filterAuthor;

        const options = ['<option value="__all">All authors</option>'];
        if (hadUnknown) {
            options.push('<option value="__unknown">Unknown author</option>');
        }
        authors.forEach((a) => {
            options.push(`<option value="${this.escapeHTML(a)}">${this.escapeHTML(a)}</option>`);
        });
        this.ui.authorFilter.innerHTML = options.join('');

        const canRestore = selected === '__all'
            || (selected === '__unknown' && hadUnknown)
            || authors.includes(selected);
        this.filterAuthor = canRestore ? selected : '__all';
        this.ui.authorFilter.value = this.filterAuthor;
    },

    refreshCategoryFilter() {
        const categories = Array.from(
            new Set(
                this.allBooks
                    .map((b) => (b.category || '').trim())
                    .filter(Boolean)
            )
        ).sort((a, b) => a.localeCompare(b, undefined, { sensitivity: 'base' }));

        const hadUncategorized = this.allBooks.some((b) => !(b.category || '').trim());
        const selected = this.filterCategory;

        const options = ['<option value="__all">All categories</option>'];
        if (hadUncategorized) {
            options.push('<option value="__uncat">Uncategorized</option>');
        }
        categories.forEach((c) => {
            options.push(`<option value="${this.escapeHTML(c)}">${this.escapeHTML(c)}</option>`);
        });

        this.ui.categoryFilter.innerHTML = options.join('');
        const canRestore = selected === '__all'
            || (selected === '__uncat' && hadUncategorized)
            || categories.includes(selected);
        this.filterCategory = canRestore ? selected : '__all';
        this.ui.categoryFilter.value = this.filterCategory;
    },

    refreshSubcategoryFilter() {
        const selectedCategory = this.filterCategory;
        if (selectedCategory === '__all' || selectedCategory === '__uncat') {
            this.ui.subcategoryFilter.innerHTML = '<option value="__all">All sub-categories</option>';
            this.ui.subcategoryFilter.disabled = true;
            this.filterSubcategory = '__all';
            return;
        }

        const inCategory = this.allBooks.filter((b) => ((b.category || '').trim()) === selectedCategory);
        const subcategories = Array.from(
            new Set(inCategory.map((b) => (b.subcategory || '').trim()).filter(Boolean))
        ).sort((a, b) => a.localeCompare(b, undefined, { sensitivity: 'base' }));
        const hasNoSubcategory = inCategory.some((b) => !(b.subcategory || '').trim());

        const selected = this.filterSubcategory;
        const options = ['<option value="__all">All sub-categories</option>'];
        if (hasNoSubcategory) {
            options.push('<option value="__none">No sub-category</option>');
        }
        subcategories.forEach((s) => {
            options.push(`<option value="${this.escapeHTML(s)}">${this.escapeHTML(s)}</option>`);
        });
        this.ui.subcategoryFilter.innerHTML = options.join('');
        this.ui.subcategoryFilter.disabled = false;

        const canRestore = selected === '__all'
            || (selected === '__none' && hasNoSubcategory)
            || subcategories.includes(selected);
        this.filterSubcategory = canRestore ? selected : '__all';
        this.ui.subcategoryFilter.value = this.filterSubcategory;
    },

    applyFiltersAndRender() {
        this.applyFilters();
        this.render(true);
    },

    // applyFilters recomputes filteredBooks without touching the DOM, so a
    // caller that wants to keep the reader's position can re-filter and then
    // render deliberately.
    applyFilters() {
        const term = (this.ui.search.value || '').toLowerCase();
        this.filteredBooks = this.allBooks.filter((b) => {
            const author = (b.author || '').trim();
            const category = (b.category || '').trim();
            const subcategory = (b.subcategory || '').trim();

            let authorMatch = true;
            if (this.filterAuthor === '__unknown') {
                authorMatch = author === '';
            } else if (this.filterAuthor !== '__all') {
                authorMatch = author === this.filterAuthor;
            }
            if (!authorMatch) {
                return false;
            }

            let categoryMatch = true;
            if (this.filterCategory === '__uncat') {
                categoryMatch = category === '';
            } else if (this.filterCategory !== '__all') {
                categoryMatch = category === this.filterCategory;
            }
            if (!categoryMatch) {
                return false;
            }

            let subcategoryMatch = true;
            if (this.filterSubcategory === '__none') {
                subcategoryMatch = subcategory === '';
            } else if (this.filterSubcategory !== '__all') {
                subcategoryMatch = subcategory === this.filterSubcategory;
            }
            if (!subcategoryMatch) {
                return false;
            }

            if (!term) {
                return true;
            }
            return (b.title || '').toLowerCase().includes(term) ||
                (b.author || '').toLowerCase().includes(term);
        });
    },

    handleScroll() {
        const threshold = 800;
        if ((window.innerHeight + window.scrollY) >= document.body.offsetHeight - threshold) {
            if (this.currentIndex < this.filteredBooks.length) {
                this.render(false);
            }
        }
    },

    handleLibraryClick(e) {
        const seriesToggle = e.target.closest('[data-series-toggle]');
        if (seriesToggle) {
            const key = seriesToggle.dataset.seriesToggle;
            this.expandedSeries[key] = !this.expandedSeries[key];
            this.render(true);
            return;
        }

        const emailButton = e.target.closest('.book-email');
        if (emailButton) {
            const id = Number(emailButton.dataset.bookId);
            const book = this.allBooks.find((b) => b.id === id);
            if (book) {
                this.openEmailModal(book);
            }
            return;
        }

        const infoButton = e.target.closest('.book-info');
        if (infoButton) {
            const id = Number(infoButton.dataset.bookId);
            const book = this.allBooks.find((b) => b.id === id);
            if (!book) {
                return;
            }
            this.openInfoModal(book);
            return;
        }

        const editButton = e.target.closest('.edit-toggle');
        if (editButton) {
            if (!this.auth.authenticated) {
                return;
            }
            const id = Number(editButton.dataset.bookId);
            const book = this.allBooks.find((b) => b.id === id);
            if (!book) {
                return;
            }
            this.openModal(book);
            return;
        }

        const coverButton = e.target.closest('.change-cover');
        if (!coverButton) {
            return;
        }
        if (!this.auth.authenticated) {
            return;
        }

        const id = Number(coverButton.dataset.bookId);
        const book = this.allBooks.find((b) => b.id === id);
        if (!book) {
            return;
        }
        this.openCoverModal(book);
    },

    async openCoverModal(book) {
        if (!this.auth.authenticated) {
            this.ui.authStatus.textContent = 'Admin login required.';
            return;
        }
        this.coverModalBookId = book.id;
        this.coverCandidatesByKey = {};
        this.ui.coverModalBook.textContent = `Book #${book.id} | ${book.title || 'Untitled'}`;
        this.ui.coverModalStatus.textContent = 'Loading cover candidates...';
        this.ui.coverGrid.innerHTML = '';
        this.ui.coverWriteEPUB.checked = false;
        this.ui.coverModal.classList.remove('hidden');

        try {
            const response = await fetch(`/api/books/${book.id}/covers/candidates`);
            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Cover candidate lookup failed (${response.status})`);
            }
            const payload = await response.json();
            const candidates = payload.candidates || [];
            this.coverCandidatesByKey = {};
            if (candidates.length === 0) {
                this.ui.coverModalStatus.textContent = 'No suitable cover images found in this EPUB.';
                this.ui.coverModalApply.disabled = true;
                return;
            }

            this.ui.coverModalApply.disabled = false;
            this.renderCoverCandidates(candidates);
            this.ui.coverModalStatus.textContent = `Loaded ${candidates.length} cover candidates.`;
        } catch (err) {
            this.ui.coverModalStatus.textContent = `Error: ${err.message}`;
            this.ui.coverModalApply.disabled = true;
            console.error(err);
        }
    },

    openInfoModal(book) {
        this.infoModalBookId = book.id;
        this.ui.infoModalBook.textContent = `Book #${book.id} | ${book.title || 'Untitled'}`;

        const rows = [
            ['Title', book.title || '-'],
            ['Author', book.author || '-'],
            ['Category', book.category || '-'],
            ['Sub-category', book.subcategory || '-'],
            ['Description', book.description || '-'],
            ['Path', book.path || '-'],
            ['Modified', this.formatDateTime(book.mod_time)]
        ];

        this.ui.infoModalFields.innerHTML = rows.map(([label, value]) => `
            <div class="info-row">
                <div class="info-label">${this.escapeHTML(label)}</div>
                <div class="info-value">${this.escapeHTML(value)}</div>
            </div>
        `).join('');
        this.ui.infoModal.classList.remove('hidden');
    },

    closeInfoModal() {
        this.infoModalBookId = null;
        this.ui.infoModal.classList.add('hidden');
    },

    // syncEmailStatus asks whether the server can email books; the button is
    // only shown when it can.
    async syncEmailStatus() {
        try {
            const response = await fetch('/api/email/status');
            if (response.ok) {
                const data = await response.json();
                this.email = {
                    enabled: Boolean(data.enabled),
                    from: data.from || '',
                    domains: Array.isArray(data.domains) ? data.domains : []
                };
            }
        } catch (err) {
            console.error(err);
        }
    },

    savedEmailAddress() {
        try {
            return localStorage.getItem('gopds.emailTo') || '';
        } catch (err) {
            return '';
        }
    },

    openEmailModal(book) {
        this.emailModalBookId = book.id;
        this.ui.emailModalBook.textContent = `${book.title || 'Untitled'}${book.author ? ' | ' + book.author : ''}`;
        this.ui.emailTo.value = this.savedEmailAddress();
        this.ui.emailStatus.textContent = '';
        this.ui.emailSend.disabled = false;

        const hints = [];
        if (this.email.domains.length) {
            hints.push(`Books can be sent to ${this.email.domains.map((d) => '@' + d).join(', ')} addresses.`);
        }
        if (this.email.from) {
            hints.push(`Kindle only accepts it if ${this.email.from} is on your Amazon "Approved Personal Document E-mail List".`);
        }
        this.ui.emailHint.textContent = hints.join(' ');

        this.ui.emailModal.classList.remove('hidden');
        this.ui.emailTo.focus();
    },

    closeEmailModal() {
        this.emailModalBookId = null;
        this.ui.emailModal.classList.add('hidden');
    },

    async sendBookEmail(e) {
        e.preventDefault();
        const bookId = this.emailModalBookId;
        const to = (this.ui.emailTo.value || '').trim();
        if (!bookId || !to) {
            return;
        }
        try {
            localStorage.setItem('gopds.emailTo', to);
        } catch (err) {
            // Remembering the address is a convenience only.
        }

        this.ui.emailSend.disabled = true;
        this.ui.emailStatus.textContent = 'Sending...';
        try {
            const response = await fetch(`/api/books/${bookId}/email`, {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ to })
            });
            if (!response.ok) {
                const msg = await response.text();
                throw new Error(msg.trim() || `Sending failed (${response.status})`);
            }
            const data = await response.json();
            if (this.emailModalBookId !== bookId) {
                return;
            }
            const notes = [];
            if (data.fixes && data.fixes.length) {
                notes.push(`${data.fixes.length} Kindle compatibility fix${data.fixes.length === 1 ? '' : 'es'} applied`);
            }
            if (data.warnings && data.warnings.length) {
                notes.push(`warning: ${data.warnings.join('; ')}`);
            }
            this.ui.emailStatus.textContent =
                `Sent to ${data.to}. It should reach your Kindle within a few minutes.${notes.length ? ' (' + notes.join('; ') + ')' : ''}`;
        } catch (err) {
            this.ui.emailStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            this.ui.emailSend.disabled = false;
        }
    },

    closeCoverModal() {
        this.coverModalBookId = null;
        this.coverCandidatesByKey = {};
        this.ui.coverModal.classList.add('hidden');
        this.restoreReviewModal();
    },

    renderCoverCandidates(candidates) {
        this.coverCandidatesByKey = {};
        candidates.forEach((c) => {
            if (c && c.key) {
                this.coverCandidatesByKey[c.key] = c;
            }
        });

        // What to pre-select, and what to call it.
        //
        // This used to check `c.is_current || idx === 0`, so when nothing
        // matched the first candidate was checked anyway and the form looked
        // as though it were showing the cover in use. On a book whose package
        // document declares no cover that is a guess wearing the clothes of a
        // fact -- and the guess and the displayed cover were often different
        // images, which is exactly how this was noticed.
        const currentIdx = candidates.findIndex((c) => c.is_current);
        const declaredIdx = candidates.findIndex((c) => c.declared);
        const preselect = currentIdx >= 0 ? currentIdx : declaredIdx;

        this.ui.coverGrid.innerHTML = candidates.map((c, idx) => {
            const badges = [];
            if (c.is_current) {
                badges.push('in use now');
            }
            if (c.declared) {
                badges.push('named by the book');
            }
            const meta = [
                c.width > 0 && c.height > 0 ? `${c.width}x${c.height}` : '',
                this.escapeHTML(c.media_type || ''),
                c.source ? this.escapeHTML(c.source) : '',
                ...badges,
            ].filter(Boolean).join(' | ');
            return `
            <label class="cover-option">
                <input type="radio" name="cover-candidate" value="${this.escapeHTML(c.key)}" ${idx === preselect ? 'checked' : ''}>
                <img src="${this.escapeHTML(c.preview_url)}" alt="${this.escapeHTML(c.name)}">
                <span>${this.escapeHTML(c.name)}</span>
                <small>${meta}</small>
            </label>`;
        }).join('');

        if (currentIdx < 0 && candidates.length > 0) {
            const note = declaredIdx >= 0
                ? 'The cover on screen is not one of these images; the one named by the book is pre-selected.'
                : 'The cover on screen is not one of these images, and the book does not name one. Nothing is pre-selected.';
            this.ui.coverModalStatus.textContent = note;
        }
    },

    async fetchOnlineCoverCandidates() {
        if (!this.coverModalBookId) {
            return;
        }
        console.info('[covers] online lookup start', {
            bookId: this.coverModalBookId
        });
        this.ui.coverFetchOnline.disabled = true;
        this.ui.coverModalStatus.textContent = 'Searching online covers (Wikipedia/Open Library)...';
        try {
            const response = await fetch(`/api/books/${this.coverModalBookId}/covers/online`);
            if (response.status === 429) {
                const secs = this.noteRateLimit(response, 'Cover art hosts');
                this.ui.coverModalStatus.textContent =
                    `Cover sources are rate limiting us. Try again in ${secs}s.`;
                this.ui.coverFetchOnline.disabled = false;
                return;
            }
            console.info('[covers] online lookup response', {
                bookId: this.coverModalBookId,
                status: response.status,
                ok: response.ok
            });
            if (!response.ok) {
                const msg = await response.text();
                console.warn('[covers] online lookup failed', {
                    bookId: this.coverModalBookId,
                    status: response.status,
                    message: msg
                });
                throw new Error(msg || `Online cover lookup failed (${response.status})`);
            }
            const payload = await response.json();
            const incoming = payload.candidates || [];
            console.info('[covers] online lookup payload', {
                bookId: this.coverModalBookId,
                candidateCount: incoming.length,
                candidates: incoming.map((c) => ({
                    key: c.key,
                    source: c.source,
                    name: c.name,
                    image_url: c.image_url
                }))
            });
            if (incoming.length === 0) {
                this.ui.coverModalStatus.textContent = 'No online covers found for this title.';
                return;
            }

            const mergedMap = { ...this.coverCandidatesByKey };
            incoming.forEach((c) => {
                if (c && c.key && !mergedMap[c.key]) {
                    mergedMap[c.key] = c;
                }
            });
            const merged = Object.values(mergedMap);
            this.renderCoverCandidates(merged);
            console.info('[covers] online lookup merged', {
                bookId: this.coverModalBookId,
                totalVisibleCandidates: merged.length
            });
            this.ui.coverModalStatus.textContent = `Added ${incoming.length} online candidates.`;
            this.ui.coverModalApply.disabled = false;
        } catch (err) {
            console.error('[covers] online lookup exception', {
                bookId: this.coverModalBookId,
                error: err && err.message ? err.message : String(err)
            });
            this.ui.coverModalStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            this.ui.coverFetchOnline.disabled = false;
            console.info('[covers] online lookup end', {
                bookId: this.coverModalBookId
            });
        }
    },

    async applyCoverSelection() {
        if (!this.auth.authenticated) {
            this.ui.coverModalStatus.textContent = 'Admin login required.';
            return;
        }
        if (!this.coverModalBookId) {
            return;
        }
        const picked = this.ui.coverGrid.querySelector('input[name="cover-candidate"]:checked');
        if (!picked) {
            this.ui.coverModalStatus.textContent = 'Select a cover first.';
            return;
        }

        this.ui.coverModalApply.disabled = true;
        this.ui.coverModalStatus.textContent = 'Applying cover...';

        try {
            const pickedCandidate = this.coverCandidatesByKey[picked.value];
            const response = await fetch(`/api/books/${this.coverModalBookId}/cover`, {
                method: 'PUT',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({
                    key: picked.value,
                    image_url: pickedCandidate && pickedCandidate.remote ? pickedCandidate.image_url : '',
                    write_to_epub: Boolean(this.ui.coverWriteEPUB.checked)
                })
            });
            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Cover update failed (${response.status})`);
            }

            const payload = await response.json();
            const bookId = this.coverModalBookId;
            this.coverVersion[bookId] = Date.now();
            // Update just this card rather than re-rendering the library, so
            // the reader keeps their place.
            this.refreshBookCardCover(bookId);
            this.ui.coverModalStatus.textContent = payload.wrote_to_epub
                ? 'Cover updated in cache and EPUB.'
                : 'Cover cache updated.';

            // If this came from the review queue, show the new art and the
            // score it earns without making the user hunt for the row again.
            if (this.returnToReview) {
                this.refreshReviewRowCover(bookId);
                await this.rescoreBookQuietly(bookId);
            }

            // The work is done, so get out of the way. Leaving the modal open
            // on a success message means a second click to dismiss it, and the
            // next thing the reader wants is the page they were already on.
            this.closeCoverModal();
        } catch (err) {
            this.ui.coverModalStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            this.ui.coverModalApply.disabled = false;
        }
    },

    async openModal(book) {
        if (!this.auth.authenticated) {
            this.ui.authStatus.textContent = 'Admin login required.';
            return;
        }
        this.modalBookId = book.id;
        // Until the live read lands, the inputs hold nothing we may act on --
        // possibly the PREVIOUS book's values. Saving in that state would
        // write one book's metadata into another's file.
        this.modalFieldsLoaded = false;
        this.loadedFields = {};
        this.openLibraryResults = [];
        this.selectedOpenLibrary = null;

        this.ui.modalBook.textContent = `Book #${book.id} | ${book.title || 'Untitled'}`;
        this.ui.modalStatus.textContent = 'Loading metadata directly from EPUB...';
        this.ui.olStatus.textContent = 'Fetch Open Library results to compare fields.';
        this.ui.olResults.innerHTML = '';
        this.ui.seriesStatus.textContent = '';
        this.ui.seriesResults.innerHTML = '';

        const query = [book.title, book.author].filter(Boolean).join(' ').trim();
        this.ui.olQuery.value = query;

        this.clearRemoteFieldColumn();
        this.ui.modal.classList.remove('hidden');

        try {
            const response = await fetch(`/api/books/${book.id}/metadata/live`);
            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Live metadata lookup failed (${response.status})`);
            }

            const local = await response.json();
            this.fillLocalFields(local);
            this.ui.modalStatus.textContent = 'Live EPUB metadata loaded.';
        } catch (err) {
            this.ui.modalStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        }
    },

    closeModal() {
        this.modalBookId = null;
        this.ui.modal.classList.add('hidden');
        this.restoreReviewModal();
    },

    // AUTHOR_SEPARATOR is ';' and not ',' on purpose: a great many author
    // names are stored reversed -- "Clarke, Arthur C." -- so a comma cannot
    // tell a second author from a surname.
    fieldValueFrom(meta, key) {
        if (key === 'subjects') {
            return Array.isArray(meta.subjects) ? meta.subjects.join(', ') : '';
        }
        if (key === 'author') {
            // Show every contributor the record names. The box used to show
            // the first and nothing else, so a co-author was invisible even
            // when the file declared one.
            const list = Array.isArray(meta.authors) ? meta.authors.filter(Boolean) : [];
            if (list.length > 1) {
                return list.join(AUTHOR_SEPARATOR + ' ');
            }
            return meta.author || list[0] || '';
        }
        return meta[key] || '';
    },

    fillLocalFields(meta) {
        this.loadedFields = {};
        // How many contributors the file declares decides whether a later save
        // speaks for the whole list: dropping a co-author has to be expressible.
        this.loadedAuthorCount = Array.isArray(meta.authors)
            ? meta.authors.filter(Boolean).length
            : (meta.author ? 1 : 0);
        FIELDS.forEach((f) => {
            const value = this.fieldValueFrom(meta, f.key);
            this.ui.fieldInputs[f.key].value = value;
            // Keep what the file said, so a save can tell an edit from a
            // field nobody touched.
            this.loadedFields[f.key] = value;
        });
        this.modalFieldsLoaded = true;
    },

    // collectLocalFields returns only the fields the user actually changed.
    //
    // It used to return all ten, every time. That made a blank input
    // indistinguishable from a deliberate erasure, and the server -- which now
    // honours an explicit empty string as a clear -- would have taken it as
    // one. A field the editor never touched is no longer in the request at
    // all, so there is nothing for either side to misread.
    collectLocalFields() {
        const payload = {};
        FIELDS.forEach((f) => {
            const value = this.ui.fieldInputs[f.key].value || '';
            if (value === (this.loadedFields[f.key] || '')) {
                return;
            }
            if (f.key === 'subjects') {
                payload.subjects = value
                    .split(',')
                    .map((v) => v.trim())
                    .filter(Boolean);
                return;
            }
            if (f.key === 'author') {
                const names = value
                    .split(AUTHOR_SEPARATOR)
                    .map((v) => v.trim())
                    .filter(Boolean);
                // Send the list whenever more than one name is in play, and
                // whenever the file already had more than one -- otherwise
                // deleting a co-author would be unexpressible, since a lone
                // `author` only ever rewrites the primary element.
                if (names.length > 1 || this.loadedAuthorCount > 1) {
                    payload.authors = names;
                } else {
                    payload.author = value;
                }
                return;
            }
            payload[f.key] = value;
        });
        return payload;
    },

    async handleMetadataSubmit(e) {
        e.preventDefault();
        if (!this.auth.authenticated) {
            this.ui.modalStatus.textContent = 'Admin login required.';
            return;
        }
        if (!this.modalBookId) {
            return;
        }

        if (!this.modalFieldsLoaded) {
            this.ui.modalStatus.textContent =
                'Metadata never loaded from the EPUB -- reopen this book before saving.';
            return;
        }

        const payload = this.collectLocalFields();
        if (Object.keys(payload).length === 0) {
            // Nothing to write. Rewriting the EPUB anyway would churn the file
            // for no reason.
            this.ui.modalStatus.textContent = 'No changes.';
            this.closeModal();
            return;
        }
        this.ui.modalSave.disabled = true;
        this.ui.modalStatus.textContent = `Saving ${Object.keys(payload).length} changed field(s) to EPUB...`;

        try {
            const response = await fetch(`/api/books/${this.modalBookId}/metadata`, {
                method: 'PUT',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify(payload)
            });

            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Update failed (${response.status})`);
            }

            const updated = await response.json();
            this.fillLocalFields(updated);
            this.updateBookCardStateFromMetadata(updated);
            // Refresh the one card rather than re-rendering the library, so
            // the reader is left exactly where they were before the edit.
            this.refreshBookCard(this.modalBookId);
            this.ui.modalStatus.textContent = 'Saved to EPUB and DB cache.';
            if (this.returnToReview) {
                await this.rescoreBookQuietly(this.modalBookId);
            }
            this.closeModal();
        } catch (err) {
            this.ui.modalStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            this.ui.modalSave.disabled = false;
        }
    },

    async fetchOpenLibrary() {
        const query = this.ui.olQuery.value.trim();
        const isbn = (this.ui.fieldInputs.identifier.value || '').trim();
        if (!query && !isbn) {
            this.ui.olStatus.textContent = 'Enter a title/author query or ISBN first.';
            return;
        }

        this.ui.olFetch.disabled = true;
        this.ui.olStatus.textContent = isbn
            ? 'Fetching metadata (prioritizing ISBN lookup)...'
            : 'Fetching metadata...';

        try {
            const params = new URLSearchParams();
            if (query) {
                params.set('q', query);
            }
            if (isbn) {
                params.set('isbn', isbn);
            }
            const response = await fetch(`/api/openlibrary/search?${params.toString()}`);
            if (response.status === 429) {
                const secs = this.noteRateLimit(response, 'Metadata sources');
                this.ui.olStatus.textContent = `Metadata sources are rate limiting us. Try again in ${secs}s.`;
                return;
            }
            if (!response.ok) {
                const msg = await response.text();
                throw new Error(msg || `Open Library lookup failed (${response.status})`);
            }

            const payload = await response.json();
            this.openLibraryResults = payload.results || [];
            this.selectedOpenLibrary = null;
            this.clearRemoteFieldColumn();

            const notice = payload.notice ? ` ${payload.notice}` : '';
            if (this.openLibraryResults.length === 0) {
                this.ui.olStatus.textContent = `No results found.${notice}`;
                this.ui.olResults.innerHTML = '';
                return;
            }

            this.ui.olStatus.textContent = `Showing ${this.openLibraryResults.length} of ${payload.num_found || this.openLibraryResults.length} results.${notice}`;
            this.renderOpenLibraryResults();
            this.selectOpenLibraryResult(0);
        } catch (err) {
            this.ui.olStatus.textContent = `Error: ${err.message}`;
            this.ui.olResults.innerHTML = '';
            console.error(err);
        } finally {
            this.ui.olFetch.disabled = false;
        }
    },

    renderOpenLibraryResults() {
        this.ui.olResults.innerHTML = this.openLibraryResults.map((r, idx) => `
            <button type="button" class="ol-result-select" data-result-index="${idx}">
                ${this.escapeHTML(r.title || 'Untitled')} | ${this.escapeHTML(this.fieldValueFrom(r, 'author') || 'Unknown')} | ${this.escapeHTML(r.source || 'unknown')}
            </button>
        `).join('');
    },

    selectOpenLibraryResult(index) {
        const picked = this.openLibraryResults[index];
        if (!picked) {
            return;
        }
        this.selectedOpenLibrary = picked;

        const buttons = this.ui.olResults.querySelectorAll('[data-result-index]');
        buttons.forEach((btn) => {
            btn.classList.toggle('active', Number(btn.dataset.resultIndex) === index);
        });

        FIELDS.forEach((f) => {
            const cell = this.ui.modal.querySelector(`[data-remote="${f.key}"]`);
            if (!cell) {
                return;
            }
            cell.textContent = this.fieldValueFrom(picked, f.key) || '-';
        });
    },

    clearRemoteFieldColumn() {
        FIELDS.forEach((f) => {
            const cell = this.ui.modal.querySelector(`[data-remote="${f.key}"]`);
            if (cell) {
                cell.textContent = '-';
            }
        });
    },

    applyRemoteField(field) {
        if (!this.selectedOpenLibrary) {
            this.ui.modalStatus.textContent = 'Select an Open Library result first.';
            return;
        }

        // Applying the author of a two-author result brings both across; it
        // used to bring the first and drop the other silently.
        this.ui.fieldInputs[field].value = this.fieldValueFrom(this.selectedOpenLibrary, field);

        this.ui.modalStatus.textContent = `Applied ${field} from Open Library.`;
    },

    updateBookCardStateFromMetadata(meta) {
        if (!this.modalBookId) {
            return;
        }
        const id = this.modalBookId;
        this.allBooks = this.allBooks.map((b) => {
            if (b.id !== id) {
                return b;
            }
            return {
                ...b,
                title: meta.title || b.title,
                author: meta.author || b.author,
                description: meta.description || b.description,
                series: meta.series || '',
                series_index: meta.series_index || ''
            };
        });
        this.filteredBooks = this.filteredBooks.map((b) => {
            if (b.id !== id) {
                return b;
            }
            return {
                ...b,
                title: meta.title || b.title,
                author: meta.author || b.author,
                description: meta.description || b.description,
                series: meta.series || '',
                series_index: meta.series_index || ''
            };
        });
    },

    // findSeriesBooks asks the server which series this book belongs to and
    // which other library books are volumes of it. Nothing is written here;
    // the result is a proposal the user confirms per series.
    // Wikidata answers 429 when it is called too often and bans clients that
    // keep going, so after one both lookup buttons stay off until its
    // Retry-After has passed, with a countdown in place of the error.
    // Any upstream can rate limit us, and an empty result during a throttle is
    // not an empty catalogue. One banner reports whichever source is limiting,
    // counts down, and clears itself.
    noteRateLimit(response, fallbackSource) {
        const secs = parseInt(response.headers.get('Retry-After'), 10) || 60;
        const source = response.headers.get('X-RateLimit-Source') || fallbackSource || 'An upstream service';
        this.showRateLimit(source, secs);
        return secs;
    },

    showRateLimit(source, seconds) {
        const until = Date.now() + seconds * 1000;
        this.rateHolds = this.rateHolds || {};
        // Keep the longest outstanding hold per source.
        if (!this.rateHolds[source] || this.rateHolds[source] < until) {
            this.rateHolds[source] = until;
        }
        if (/wikidata/i.test(source)) {
            this.wikidataHoldUntil = Math.max(this.wikidataHoldUntil || 0, until);
        }
        this.startRateTicker();
    },

    startRateTicker() {
        clearInterval(this.rateTicker);
        const tick = () => {
            const now = Date.now();
            const active = Object.entries(this.rateHolds || {})
                .filter(([, until]) => until > now)
                .sort((a, b) => b[1] - a[1]);

            // Series buttons are driven off Wikidata specifically.
            const wikidataHeld = this.wikidataHeld();
            if (this.ui.seriesAuthorShelf) {
                this.ui.seriesAuthorShelf.disabled = false;
            }
            if (this.ui.seriesFind) {
                this.ui.seriesFind.disabled = wikidataHeld;
            }
            if (this.ui.seriesCleanup) {
                this.ui.seriesCleanup.disabled = wikidataHeld;
            }

            if (!active.length) {
                clearInterval(this.rateTicker);
                this.rateHolds = {};
                if (this.ui.rateBanner) {
                    this.ui.rateBanner.classList.add('hidden');
                    this.ui.rateBanner.textContent = '';
                }
                if (wikidataHeld === false && this.ui.seriesStatus
                    && /limiting requests/i.test(this.ui.seriesStatus.textContent || '')) {
                    this.ui.seriesStatus.textContent = 'Wikidata is available again.';
                }
                return;
            }

            const parts = active.map(([source, until]) => {
                const left = Math.ceil((until - now) / 1000);
                return `${source}: retry in ${left}s`;
            });
            if (this.ui.rateBanner) {
                this.ui.rateBanner.textContent =
                    `Upstream rate limit \u2014 results may be incomplete. ${parts.join(' \u00b7 ')}`;
                this.ui.rateBanner.classList.remove('hidden');
            }
            if (wikidataHeld && this.ui.seriesStatus) {
                const left = Math.ceil((this.wikidataHoldUntil - now) / 1000);
                this.ui.seriesStatus.textContent =
                    `Wikidata is limiting requests. Try again in ${left} second${left === 1 ? '' : 's'}.`;
            }
        };
        tick();
        this.rateTicker = setInterval(tick, 1000);
    },

    // Kept for the series flow, which disables its own buttons.
    holdWikidataButtons(seconds) {
        this.showRateLimit('Wikidata', seconds);
    },

    wikidataHeld() {
        return (this.wikidataHoldUntil || 0) > Date.now();
    },

    // opts.authorShelf asks for every book by the author, unnumbered, for a
    // series no source knows: Star Kingdom is a spinoff of Honor Harrington
    // set in the Honorverse and Wikidata has no item for it at all.
    async findSeriesBooks(opts) {
        if (!this.modalBookId) {
            return;
        }
        const bookId = this.modalBookId;
        const authorShelf = Boolean(opts && opts.authorShelf);
        const params = new URLSearchParams({
            title: (this.ui.fieldInputs.title.value || '').trim(),
            author: (this.ui.fieldInputs.author.value || '').trim()
        });
        if (authorShelf) {
            params.set('author_shelf', 'true');
        }
        // The author's own shelf needs no upstream, so a rate-limit hold on
        // Wikidata must not block the one path that works without it.
        if (!authorShelf && this.wikidataHeld()) {
            return;
        }
        this.ui.seriesFind.disabled = true;
        this.ui.seriesAuthorShelf.disabled = true;
        this.ui.seriesResults.innerHTML = '';
        this.ui.seriesStatus.textContent = authorShelf
            ? 'Listing every book by this author...'
            : 'Looking up series on Wikidata...';

        try {
            const response = await fetch(`/api/books/${bookId}/series/lookup?${params}`);
            if (!response.ok) {
                if (response.status === 429) {
                    this.noteRateLimit(response, 'Wikidata');
                    return;
                }
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Series lookup failed (${response.status})`);
            }
            const data = await response.json();
            if (this.modalBookId !== bookId) {
                return;
            }
            const series = Array.isArray(data.series) ? data.series : [];
            if (!series.length) {
                this.ui.seriesStatus.textContent = authorShelf
                    ? 'No other books by this author are in the library.'
                    : 'No series found. "Define Series by Hand" lists this author\u2019s books so you can build it yourself.';
                return;
            }
            if (authorShelf) {
                this.ui.seriesStatus.textContent =
                    'Name the series, tick its books and number them, then apply. Nothing is written until you do.';
            } else {
                this.ui.seriesStatus.textContent = series.length > 1
                    ? `This book belongs to ${series.length} series. Apply the one you want.`
                    : 'Review the matches, then apply.';
            }
            this.renderSeriesProposals(series);
        } catch (err) {
            this.ui.seriesStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            this.ui.seriesFind.disabled = this.wikidataHeld();
            this.ui.seriesAuthorShelf.disabled = false;
        }
    },

    renderSeriesProposals(series) {
        // A series name already typed into the editor wins over Wikidata's,
        // but only when there is a single series it could refer to.
        const typedName = (this.ui.fieldInputs.series.value || '').trim();

        this.ui.seriesResults.innerHTML = series.map((p) => {
            const entries = Array.isArray(p.entries) ? p.entries : [];
            const name = series.length === 1 && typedName ? typedName : p.name;
            const rows = entries.map((entry) => {
                const index = this.formatSeriesIndex(entry.index);
                const matches = Array.isArray(entry.matches) ? entry.matches : [];
                if (!matches.length) {
                    return `
                        <div class="series-row series-row-missing">
                            <span></span>
                            <span class="series-row-index">${this.escapeHTML(index)}</span>
                            <span>${this.escapeHTML(entry.title)}</span>
                            <span class="series-row-local">Not in library</span>
                        </div>`;
                }
                return matches.map((m) => {
                    const current = m.series
                        ? `${m.series}${m.series_index ? ' #' + this.formatSeriesIndex(m.series_index) : ''}`
                        : 'no series';
                    // Volumes Wikidata gives no position for start unchecked:
                    // there is no index to write until the user supplies one.
                    return `
                        <div class="series-row">
                            <input type="checkbox" data-series-book="${m.book_id}" ${index ? 'checked' : ''} aria-label="Apply to ${this.escapeHTML(m.title)}">
                            <input class="series-row-index" data-series-index value="${this.escapeHTML(index)}" aria-label="Series index">
                            <span>${this.escapeHTML(entry.title)}</span>
                            <span class="series-row-local">#${m.book_id} ${this.escapeHTML(m.title)} <em>(${this.escapeHTML(current)})</em></span>
                        </div>`;
                }).join('');
            }).join('');

            return `
                <div class="series-block">
                    <div class="series-block-head">
                        <label>Series name <input data-series-name value="${this.escapeHTML(name)}"></label>
                        <span class="edit-status">${p.matched} in library, ${entries.length} in series${
                            p.source === 'author'
                                ? ' | every book by this author \u2014 tick the ones in this series and number them'
                                : p.source === 'library'
                                ? ' | the series already recorded on these books'
                                : p.source === 'filename'
                                ? ' | read from the books\u2019 own filenames, not from Wikidata'
                                : (p.source === 'wikidata+wikipedia'
                                    ? ' | Wikidata plus the volume list from its Wikipedia article'
                                    : (p.author_verified
                                        ? ' | Wikidata, author confirmed'
                                        : ' | Wikidata calls this a book series but names no author'))
                        }</span>
                    </div>
                    <div class="series-rows">
                        <div class="series-row series-row-head">
                            <span></span><span>#</span><span>Volume</span><span>Library book (current series)</span>
                        </div>
                        ${rows}
                    </div>
                    <div class="modal-actions">
                        <button type="button" data-series-apply="1">Write Series to Checked Books</button>
                        <div class="edit-status" data-series-apply-status></div>
                    </div>
                </div>`;
        }).join('');
    },

    async applySeriesProposal(block) {
        if (!block) {
            return;
        }
        const status = block.querySelector('[data-series-apply-status]');
        const button = block.querySelector('[data-series-apply]');
        const name = (block.querySelector('[data-series-name]').value || '').trim();
        const items = [];
        let missingIndex = false;
        block.querySelectorAll('[data-series-book]:checked').forEach((box) => {
            const index = (box.closest('.series-row').querySelector('[data-series-index]').value || '').trim();
            if (!index) {
                missingIndex = true;
            }
            items.push({ book_id: Number(box.dataset.seriesBook), series_index: index });
        });

        if (!name) {
            status.textContent = 'Enter a series name.';
            return;
        }
        if (!items.length) {
            status.textContent = 'No books are checked.';
            return;
        }
        if (missingIndex) {
            status.textContent = 'Give every checked book an index, or uncheck it.';
            return;
        }

        button.disabled = true;
        status.textContent = `Writing series to ${items.length} EPUB${items.length === 1 ? '' : 's'}...`;
        try {
            const response = await fetch('/api/admin/series/apply', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ series: name, items })
            });
            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Series update failed (${response.status})`);
            }
            const data = await response.json();
            const results = Array.isArray(data.results) ? data.results : [];
            const done = {};
            results.filter((r) => r.ok).forEach((r) => { done[r.book_id] = r; });
            const failed = results.filter((r) => !r.ok);

            const patch = (b) => (done[b.id]
                ? { ...b, series: done[b.id].series, series_index: done[b.id].series_index }
                : b);
            this.allBooks = this.allBooks.map(patch);
            this.filteredBooks = this.filteredBooks.map(patch);

            // Keep the open editor in step, or a later "Save All Fields"
            // would write the old series value back over this one.
            if (this.modalBookId && done[this.modalBookId]) {
                this.ui.fieldInputs.series.value = done[this.modalBookId].series;
                this.ui.fieldInputs.series_index.value = done[this.modalBookId].series_index;
            }
            this.applyFilters();
            this.renderPreservingPosition();

            status.textContent = failed.length
                ? `Updated ${data.updated} of ${results.length}. Failed: ${failed.map((r) => `#${r.book_id} (${r.error})`).join('; ')}`
                : `Updated ${data.updated} book${data.updated === 1 ? '' : 's'}.`;
        } catch (err) {
            status.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            button.disabled = false;
        }
    },

    // findSeriesCleanup asks the server how every book of this series should
    // be titled, credited and numbered. Nothing is written until the user
    // applies the checked rows.
    async findSeriesCleanup() {
        if (!this.modalBookId) {
            return;
        }
        const bookId = this.modalBookId;
        const params = new URLSearchParams({
            title: (this.ui.fieldInputs.title.value || '').trim(),
            author: (this.ui.fieldInputs.author.value || '').trim()
        });
        if (this.wikidataHeld()) {
            return;
        }
        this.ui.seriesCleanup.disabled = true;
        this.ui.seriesResults.innerHTML = '';
        this.ui.seriesStatus.textContent = 'Checking the series against Wikidata...';

        try {
            const response = await fetch(`/api/books/${bookId}/series/cleanup?${params}`);
            if (!response.ok) {
                if (response.status === 429) {
                    this.noteRateLimit(response, 'Wikidata');
                    return;
                }
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Series cleanup failed (${response.status})`);
            }
            const data = await response.json();
            if (this.modalBookId !== bookId) {
                return;
            }
            const items = Array.isArray(data.items) ? data.items : [];
            if (!items.length) {
                this.ui.seriesStatus.textContent = `${data.series}: all ${data.unchanged} book${data.unchanged === 1 ? '' : 's'} already clean.`;
                return;
            }
            this.ui.seriesStatus.textContent = data.source === 'wikidata'
                ? 'Review the changes, then apply.'
                : 'Wikidata has no list for this series; changes come from the titles alone. Review carefully.';
            this.renderSeriesCleanup(data);
        } catch (err) {
            this.ui.seriesStatus.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            this.ui.seriesCleanup.disabled = this.wikidataHeld();
        }
    },

    renderSeriesCleanup(data) {
        const items = Array.isArray(data.items) ? data.items : [];
        const missing = Array.isArray(data.missing) ? data.missing : [];
        const labels = { title: 'Title', author: 'Author', series: 'Series', series_index: '#' };
        this.cleanupItems = {};

        const rows = items.map((item) => {
            this.cleanupItems[item.book_id] = item;
            const changes = Array.isArray(item.changes) ? item.changes : [];
            const lines = changes.map((field) => {
                const before = field === 'series_index'
                    ? this.formatSeriesIndex(item.current[field])
                    : item.current[field];
                const after = field === 'series_index'
                    ? this.formatSeriesIndex(item.proposed[field])
                    : item.proposed[field];
                return `
                    <div class="cleanup-change">
                        <span class="cleanup-field">${labels[field] || field}</span>
                        <span class="cleanup-old">${this.escapeHTML(before || '(none)')}</span>
                        <span class="cleanup-new">${this.escapeHTML(after)}</span>
                    </div>`;
            }).join('');
            const notes = [];
            if (!item.verified) {
                notes.push('not on Wikidata: from title only');
            }
            if (item.locked) {
                notes.push('locked: unchecked');
            }
            // Locked books were curated by hand, so they start unchecked.
            return `
                <div class="cleanup-row">
                    <input type="checkbox" data-cleanup-book="${item.book_id}" ${item.locked ? '' : 'checked'} aria-label="Apply to book ${item.book_id}">
                    <span class="series-row-index">${this.escapeHTML(this.formatSeriesIndex(item.proposed.series_index))}</span>
                    <div>
                        <div class="cleanup-book">#${item.book_id} ${this.escapeHTML(item.proposed.title)}${notes.length ? ` <em>(${notes.join('; ')})</em>` : ''}</div>
                        ${lines}
                    </div>
                </div>`;
        }).join('');

        const missingNote = missing.length
            ? `<div class="series-row-local">Not in library: ${missing.map((m) => this.escapeHTML(`${this.formatSeriesIndex(m.index) ? '#' + this.formatSeriesIndex(m.index) + ' ' : ''}${m.title}`)).join(', ')}</div>`
            : '';

        this.ui.seriesResults.innerHTML = `
            <div class="series-block">
                <div class="series-block-head">
                    <strong>${this.escapeHTML(data.series)}</strong>
                    <span class="edit-status">${items.length} to fix, ${data.unchanged} already clean${data.source === 'wikidata' ? ', checked against Wikidata' : ''}</span>
                </div>
                <div class="series-rows">${rows}</div>
                ${missingNote}
                <div class="modal-actions">
                    <button type="button" data-cleanup-apply="1">Write Changes to Checked EPUBs</button>
                    <div class="edit-status" data-cleanup-apply-status></div>
                </div>
            </div>`;
    },

    async applySeriesCleanup(block) {
        if (!block) {
            return;
        }
        const status = block.querySelector('[data-cleanup-apply-status]');
        const button = block.querySelector('[data-cleanup-apply]');
        const items = [];
        block.querySelectorAll('[data-cleanup-book]:checked').forEach((box) => {
            const item = (this.cleanupItems || {})[box.dataset.cleanupBook];
            if (!item) {
                return;
            }
            // Send only the changed fields: the server leaves empty ones alone.
            const out = { book_id: item.book_id };
            (item.changes || []).forEach((field) => {
                if (field === 'author') {
                    out.authors = item.proposed.authors || [item.proposed.author];
                } else {
                    out[field] = item.proposed[field];
                }
            });
            items.push(out);
        });
        if (!items.length) {
            status.textContent = 'No books are checked.';
            return;
        }

        button.disabled = true;
        status.textContent = `Writing ${items.length} EPUB${items.length === 1 ? '' : 's'}...`;
        try {
            const response = await fetch('/api/admin/series/cleanup/apply', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ items })
            });
            if (!response.ok) {
                if (response.status === 401) {
                    await this.syncAuthStatus();
                }
                const msg = await response.text();
                throw new Error(msg || `Series cleanup failed (${response.status})`);
            }
            const data = await response.json();
            const results = Array.isArray(data.results) ? data.results : [];
            const done = {};
            results.filter((r) => r.ok).forEach((r) => { done[r.book_id] = r.book; });
            const failed = results.filter((r) => !r.ok);

            const patch = (b) => (done[b.id] ? { ...b, ...done[b.id] } : b);
            this.allBooks = this.allBooks.map(patch);
            this.filteredBooks = this.filteredBooks.map(patch);

            // Keep the open editor in step, or a later "Save All Fields"
            // would write the old values back.
            const mine = this.modalBookId && done[this.modalBookId];
            if (mine) {
                ['title', 'author', 'series', 'series_index'].forEach((field) => {
                    this.ui.fieldInputs[field].value = mine[field] || '';
                });
            }
            block.querySelectorAll('[data-cleanup-book]').forEach((box) => {
                if (done[box.dataset.cleanupBook]) {
                    box.checked = false;
                    box.disabled = true;
                }
            });
            this.applyFilters();
            this.renderPreservingPosition();

            status.textContent = failed.length
                ? `Updated ${data.updated} of ${results.length}. Failed: ${failed.map((r) => `#${r.book_id} (${r.error})`).join('; ')}`
                : `Updated ${data.updated} book${data.updated === 1 ? '' : 's'}.`;
        } catch (err) {
            status.textContent = `Error: ${err.message}`;
            console.error(err);
        } finally {
            button.disabled = false;
        }
    },

    render(reset = false) {
        if (reset) {
            this.currentIndex = 0;
            this.ui.library.innerHTML = '';
        }

        const entries = this.displayEntries();
        const nextBatch = entries.slice(this.currentIndex, this.currentIndex + this.itemsPerPage);
        const fragment = document.createDocumentFragment();

        nextBatch.forEach((entry) => {
            fragment.appendChild(entry.series
                ? this.buildSeriesCard(entry)
                : this.buildBookCard(entry.book));
        });

        this.ui.library.appendChild(fragment);
        this.currentIndex += this.itemsPerPage;

        if (!entries.length) {
            this.ui.library.innerHTML =
                '<div class="library-empty">No books match the current filters.</div>';
        }
    },

    // displayEntries collapses multi-book series into a single card so a long
    // series reads as one shelf entry instead of a dozen near-identical covers.
    // A series the user has expanded renders its volumes inline.
    displayEntries() {
        if (!this.groupSeries) {
            return this.filteredBooks.map((book) => ({ book }));
        }

        const groups = new Map();
        const entries = [];

        this.filteredBooks.forEach((book) => {
            const info = this.seriesInfo(book);
            if (!info) {
                entries.push({ book });
                return;
            }
            const key = `${(book.author || '').toLowerCase()}|${info.name.toLowerCase()}`;
            if (!groups.has(key)) {
                const group = { series: info.name, author: book.author, books: [], key };
                groups.set(key, group);
                entries.push(group);
            }
            groups.get(key).books.push({ book, index: info.index });
        });

        // A "series" of one is just a book.
        const flattened = [];
        entries.forEach((entry) => {
            if (!entry.series) {
                flattened.push(entry);
                return;
            }
            if (entry.books.length < 2) {
                flattened.push({ book: entry.books[0].book });
                return;
            }
            entry.books.sort((a, b) => (Number(a.index) || 0) - (Number(b.index) || 0));
            flattened.push(entry);
            if (this.expandedSeries[entry.key]) {
                entry.books.forEach((b) => flattened.push({ book: b.book, inSeries: true }));
            }
        });
        return flattened;
    },

    // seriesInfo reads the structured series fields the scanner extracts.
    // Falls back to parsing the title for books indexed before series columns
    // existed, so an un-rescanned library still groups correctly.
    seriesInfo(book) {
        const name = String(book.series || '').trim();
        if (name) {
            return { name, index: this.formatSeriesIndex(book.series_index) };
        }
        const named = SERIES_NAMED_RE.exec(String(book.title || ''));
        if (named && named[1] && !/\d/.test(named[1])) {
            return { name: named[1].trim(), index: named[2] };
        }
        return null;
    },

    // Calibre stores series positions as floats ("1.0"); show "1" but keep
    // genuine half-numbers like "2.5" that mark novellas.
    formatSeriesIndex(raw) {
        const v = String(raw || '').trim();
        if (!v) {
            return '';
        }
        const n = Number(v);
        return Number.isFinite(n) ? String(n) : v;
    },

    buildBookCard(book) {
        const el = document.createElement('div');
        el.className = 'book';
        // Tagged so a cover change can refresh this one card in place. A full
        // re-render resets the infinite-scroll position and throws the reader
        // back to the top of the library.
        el.dataset.bookId = book.id;
        const coverV = this.coverVersion[book.id] || 0;
        const info = this.seriesInfo(book);
        const badge = info
            ? `<span class="series-badge" title="${this.escapeHTML(info.name)}">${this.escapeHTML(info.name)}${info.index ? ' #' + this.escapeHTML(info.index) : ''}</span>`
            : '';
        el.innerHTML = `
            <a href="/download/${book.id}">
                <img src="/covers/${book.id}.jpg?v=${coverV}"
                     alt="${this.escapeHTML(book.title || '')}"
                     loading="lazy"
                     onerror="this.onerror=null;this.src=App.COVER_PLACEHOLDER;this.classList.add('cover-missing')">
            </a>
            <span class="book-title">${this.escapeHTML(book.title || '')}</span>
            <small>${this.escapeHTML(book.author || '')}</small>
            ${badge}
            <div class="book-actions">
                <a class="book-download" href="/download/${book.id}">Download</a>
                ${this.email.enabled ? `<button type="button" class="book-email" data-book-id="${book.id}">Email Book</button>` : ''}
                <button type="button" class="book-info" data-book-id="${book.id}">Book Info</button>
                ${this.auth.authenticated ? `<button type="button" class="edit-toggle" data-book-id="${book.id}">Edit Metadata</button>` : ''}
                ${this.auth.authenticated ? `<button type="button" class="change-cover" data-book-id="${book.id}">Change Cover</button>` : ''}
            </div>
        `;
        return el;
    },

    buildSeriesCard(group) {
        const el = document.createElement('div');
        el.className = 'book book-series';
        const expanded = Boolean(this.expandedSeries[group.key]);
        const covers = group.books.slice(0, 3).map((b, i) => {
            const v = this.coverVersion[b.book.id] || 0;
            return `<img class="series-cover series-cover-${i}" src="/covers/${b.book.id}.jpg?v=${v}"
                        alt="" loading="lazy"
                        onerror="this.onerror=null;this.src=App.COVER_PLACEHOLDER">`;
        }).join('');

        el.innerHTML = `
            <div class="series-stack" data-series-toggle="${this.escapeHTML(group.key)}">
                ${covers}
                <span class="series-count">${group.books.length}</span>
            </div>
            <span class="book-title">${this.escapeHTML(group.series)}</span>
            <small>${this.escapeHTML(group.author || '')}</small>
            <span class="series-badge">${group.books.length} books</span>
            <div class="book-actions">
                <button type="button" class="series-expand" data-series-toggle="${this.escapeHTML(group.key)}">
                    ${expanded ? 'Collapse' : 'Show all'}
                </button>
            </div>
        `;
        return el;
    },

    createReviewModal() {
        const modal = document.createElement('div');
        modal.id = 'review-modal';
        modal.className = 'modal hidden';
        modal.innerHTML = `
            <div class="modal-backdrop" data-close-review="1"></div>
            <div class="modal-dialog review-dialog" role="dialog" aria-modal="true" aria-label="Metadata review queue">
                <div class="modal-header">
                    <h2>Metadata Review</h2>
                    <button type="button" id="review-close" class="modal-close" aria-label="Close">&times;</button>
                </div>
                <div class="review-summary" id="review-summary">Loading library quality...</div>
                <div class="review-controls">
                    <select id="review-flag" aria-label="Filter by issue">
                        <option value="">All issues</option>
                    </select>
                    <button type="button" id="review-enrich"
                        title="PREVIEW ONLY - changes nothing.&#10;&#10;Looks up the worst-scoring books on Open Library and Google Books, and lists the missing descriptions, ISBNs, publishers, dates and subjects it could fill in. Review the list before applying.">Preview Metadata Fixes</button>
                    <button type="button" id="review-enrich-apply"
                        title="WRITES to the database cache (your EPUB files are not modified).&#10;&#10;Fills in ONLY empty fields, and only when a match is certain - an ISBN that agrees, or a title and author that both match closely. Anything less certain is added to this review list for you to decide. Books you have Locked are skipped.">Fill Missing Metadata</button>
                    <button type="button" id="review-covers"
                        title="PREVIEW ONLY - changes nothing.&#10;&#10;Searches Open Library and Google Books for better artwork for books whose cover is missing, too small, or the wrong shape, and reports what it found.">Preview Cover Upgrades</button>
                    <button type="button" id="review-covers-apply"
                        title="WRITES to the cover cache (your EPUB files are not modified).&#10;&#10;Replaces a cover only when the replacement is clearly better - bigger and correctly book-shaped. Lateral swaps are rejected.">Replace Poor Covers</button>
                    <span class="edit-status" id="review-enrich-status"></span>
                </div>
                <div id="review-list" class="review-list"></div>
                <div class="review-pager">
                    <button type="button" id="review-prev">Previous</button>
                    <span id="review-page-label"></span>
                    <button type="button" id="review-next">Next</button>
                </div>
            </div>
        `;
        document.body.appendChild(modal);

        this.ui.reviewModal = modal;
        this.ui.reviewClose = modal.querySelector('#review-close');
        this.ui.reviewSummary = modal.querySelector('#review-summary');
        this.ui.reviewFlag = modal.querySelector('#review-flag');
        this.ui.reviewList = modal.querySelector('#review-list');
        this.ui.reviewPrev = modal.querySelector('#review-prev');
        this.ui.reviewNext = modal.querySelector('#review-next');
        this.ui.reviewPageLabel = modal.querySelector('#review-page-label');
        this.ui.reviewEnrich = modal.querySelector('#review-enrich');
        this.ui.reviewEnrichApply = modal.querySelector('#review-enrich-apply');
        this.ui.reviewEnrichStatus = modal.querySelector('#review-enrich-status');
        this.ui.reviewCovers = modal.querySelector('#review-covers');
        this.ui.reviewCoversApply = modal.querySelector('#review-covers-apply');

        this.ui.reviewClose.addEventListener('click', () => this.closeReviewModal());
        modal.addEventListener('click', (e) => {
            if (e.target.dataset.closeReview === '1') {
                this.closeReviewModal();
            }
        });
        this.ui.reviewFlag.addEventListener('change', (e) => {
            this.reviewFlag = e.target.value;
            this.reviewPage = 1;
            this.loadReviewQueue();
        });
        this.ui.reviewPrev.addEventListener('click', () => {
            if (this.reviewPage > 1) {
                this.reviewPage -= 1;
                this.loadReviewQueue();
            }
        });
        this.ui.reviewNext.addEventListener('click', () => {
            if (this.reviewPage * 25 < this.reviewTotal) {
                this.reviewPage += 1;
                this.loadReviewQueue();
            }
        });
        this.ui.reviewEnrich.addEventListener('click', () => this.startEnrichment(false));
        this.ui.reviewEnrichApply.addEventListener('click', () => this.startEnrichment(true));
        this.ui.reviewCovers.addEventListener('click', () => this.upgradeCovers(false));
        this.ui.reviewCoversApply.addEventListener('click', () => this.upgradeCovers(true));
        this.ui.reviewList.addEventListener('click', (e) => this.handleReviewListClick(e));
    },

    async openReviewModal() {
        if (!this.auth.authenticated) {
            return;
        }
        this.ui.reviewModal.classList.remove('hidden');
        this.reviewPage = 1;
        await Promise.all([this.loadQualitySummary(), this.loadReviewQueue()]);
        await this.syncEnrichStatus();
    },

    closeReviewModal() {
        this.returnToReview = false;
        this.ui.reviewModal.classList.add('hidden');
        this.stopEnrichPolling();
    },

    // Hide the review queue while an edit or cover modal is open, remembering
    // to come back to it. Stacking the dialogs would leave two scrollable
    // layers fighting for the same backdrop and Escape key.
    hideReviewModalForEditing() {
        this.returnToReview = true;
        this.ui.reviewModal.classList.add('hidden');
        this.stopEnrichPolling();
    },

    // Called from every close path of the edit and cover modals, so the user
    // lands back in the queue whether they saved, cancelled, pressed Escape,
    // or clicked the backdrop.
    restoreReviewModal() {
        if (!this.returnToReview) {
            return;
        }
        this.returnToReview = false;
        this.ui.reviewModal.classList.remove('hidden');
        // The book just edited may no longer belong in the queue.
        this.loadQualitySummary();
        this.loadReviewQueue();
    },

    async loadQualitySummary() {
        try {
            const response = await fetch('/api/admin/quality');
            if (!response.ok) {
                this.ui.reviewSummary.textContent = 'Quality summary unavailable.';
                return;
            }
            const s = await response.json();
            const avg = Math.round(s.avg_quality || 0);
            const unscored = Number(s.unscored || 0);

            // An unscored library reports an average over the handful of books
            // that happen to have rows, which reads as "quality 0/100" and is
            // badly misleading. Say plainly that a rebuild is needed instead.
            if (unscored > 0) {
                this.ui.reviewSummary.innerHTML =
                    `<strong>${unscored} of ${s.total} books have not been scored yet.</strong> ` +
                    `Run <em>Rebuild</em> (the circular-arrow button) to scan every book and ` +
                    `populate this queue. Until then these figures cover only ` +
                    `${s.scored} book${s.scored === 1 ? '' : 's'}.`;
                this.ui.reviewSummary.classList.add('review-summary-warn');
            } else {
                this.ui.reviewSummary.classList.remove('review-summary-warn');
                this.ui.reviewSummary.textContent =
                    `${s.total} books | average quality ${avg}/100 | ${s.needs_review} need review | ${s.locked} locked`;
            }

            const flags = Object.entries(s.flag_counts || {})
                .sort((a, b) => b[1] - a[1]);
            const current = this.reviewFlag;
            this.ui.reviewFlag.innerHTML =
                ['<option value="">All issues</option>']
                    .concat(flags.map(([k, v]) =>
                        `<option value="${this.escapeHTML(k)}">${this.escapeHTML(k)} (${v})</option>`))
                    .join('');
            this.ui.reviewFlag.value = current;
        } catch (err) {
            console.error(err);
            this.ui.reviewSummary.textContent = 'Quality summary unavailable.';
        }
    },

    async loadReviewQueue() {
        this.ui.reviewList.innerHTML = '<div class="review-empty">Loading...</div>';
        try {
            const params = new URLSearchParams({ page: String(this.reviewPage), limit: '25' });
            if (this.reviewFlag) {
                params.set('flag', this.reviewFlag);
            }
            const response = await fetch(`/api/admin/review?${params.toString()}`);
            if (!response.ok) {
                this.ui.reviewList.innerHTML = '<div class="review-empty">Failed to load review queue.</div>';
                return;
            }
            const payload = await response.json();
            this.reviewItems = payload.items || [];
            this.reviewTotal = payload.total || 0;
            this.renderReviewList();
        } catch (err) {
            console.error(err);
            this.ui.reviewList.innerHTML = '<div class="review-empty">Failed to load review queue.</div>';
        }
    },

    renderReviewList() {
        if (!this.reviewItems.length) {
            this.ui.reviewList.innerHTML = '<div class="review-empty">Nothing needs review here.</div>';
            this.ui.reviewPageLabel.textContent = '';
            return;
        }

        this.ui.reviewList.innerHTML = this.reviewItems.map((item) => {
            const b = item.book;
            const flags = String(item.review_flags || '')
                .split(',')
                .filter(Boolean)
                .map((f) => `<span class="review-flag">${this.escapeHTML(f)}</span>`)
                .join('');
            return `
                <div class="review-row" data-book-id="${b.id}">
                    <img class="review-cover" src="/covers/${b.id}.jpg?v=${this.coverVersion[b.id] || 0}" alt=""
                         loading="lazy"
                         onerror="this.onerror=null;this.src=App.COVER_PLACEHOLDER">
                    <div class="review-meta">
                        <div class="review-title">${this.escapeHTML(b.title || 'Untitled')}</div>
                        <div class="review-author">${this.escapeHTML(b.author || 'Unknown Author')}</div>
                        <div class="review-flags">${flags}</div>
                    </div>
                    <div class="review-score" title="Metadata quality score">${item.quality}</div>
                    <div class="review-actions">
                        <button type="button" data-review-edit="${b.id}">Edit</button>
                        <button type="button" data-review-cover="${b.id}">Cover</button>
                        <button type="button" data-review-rescore="${b.id}" title="Re-check this book's metadata and cover, and update its quality score">Rescore</button>
                        <button type="button" data-review-resolve="${b.id}">Resolve</button>
                        <button type="button" data-review-lock="${b.id}" title="Resolve and never auto-touch this book">Lock</button>
                    </div>
                </div>
            `;
        }).join('');

        const start = (this.reviewPage - 1) * 25 + 1;
        const end = Math.min(this.reviewPage * 25, this.reviewTotal);
        this.ui.reviewPageLabel.textContent = `${start}-${end} of ${this.reviewTotal}`;
    },

    async handleReviewListClick(e) {
        const target = e.target.closest('button');
        if (!target) {
            return;
        }

        const editId = target.dataset.reviewEdit;
        const coverId = target.dataset.reviewCover;
        const rescoreId = target.dataset.reviewRescore;
        const resolveId = target.dataset.reviewResolve;
        const lockId = target.dataset.reviewLock;

        if (rescoreId) {
            await this.rescoreBook(rescoreId, target);
            return;
        }

        if (editId) {
            const book = this.findBookById(editId);
            if (book) {
                this.hideReviewModalForEditing();
                this.openModal(book);
            }
            return;
        }
        if (coverId) {
            const book = this.findBookById(coverId);
            if (book) {
                this.hideReviewModalForEditing();
                this.openCoverModal(book);
            }
            return;
        }
        if (resolveId || lockId) {
            const id = resolveId || lockId;
            const locked = Boolean(lockId);
            target.disabled = true;
            try {
                const response = await fetch(`/api/admin/review/${id}/resolve`, {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify({ locked })
                });
                if (!response.ok) {
                    throw new Error(await response.text());
                }
                await Promise.all([this.loadQualitySummary(), this.loadReviewQueue()]);
            } catch (err) {
                console.error(err);
                target.disabled = false;
            }
        }
    },

    // Re-score a single book and update its row in place. Reloading the whole
    // queue would lose the user's scroll position, and the row may legitimately
    // stay in the list if issues remain.
    async rescoreBook(id, button) {
        const original = button.textContent;
        button.disabled = true;
        button.textContent = '...';
        try {
            const response = await fetch(`/api/admin/review/${id}/rescore`, { method: 'POST' });
            if (!response.ok) {
                throw new Error(await response.text());
            }
            const result = await response.json();
            this.applyRescoreToRow(id, result);
            this.loadQualitySummary();
        } catch (err) {
            console.error(err);
            button.title = `Rescore failed: ${err.message}`;
        } finally {
            button.disabled = false;
            button.textContent = original;
        }
    },

    // Point a review row's thumbnail at the freshly written cover. The browser
    // caches /covers/{id}.jpg aggressively, so the version query is what makes
    // the new image actually appear.
    // Re-render the library but put the reader back where they were.
    //
    // For an edit that changes one book, refreshBookCard is better: it touches
    // nothing else. This is for edits that restructure the view -- applying a
    // series across several books -- where a re-render is genuinely needed but
    // being thrown to the top of the library is still not what anyone asked
    // for. Enough pages are rebuilt to cover what had been scrolled through,
    // then the scroll offset is restored.
    renderPreservingPosition() {
        const y = window.scrollY;
        const loaded = Math.max(this.currentIndex, this.itemsPerPage);
        this.render(true);
        let guard = 0;
        while (this.currentIndex < loaded
               && this.currentIndex < this.displayEntries().length
               && guard < 200) {
            this.render(false);
            guard += 1;
        }
        window.scrollTo({ top: y, left: 0, behavior: 'auto' });
    },

    // Rebuild one grid card from the updated book, in place.
    //
    // The in-memory book has already been updated, so a full
    // applyFiltersAndRender() only costs the reader their position: it clears
    // the library and resets currentIndex to 0, discarding every page they
    // scrolled through. Replacing the single card keeps the scroll offset and
    // the loaded pages.
    //
    // An edit that moves the book under the active search or sort is left
    // where it is until the next natural render. Having it vanish from under
    // the cursor the moment it is saved is worse than having it briefly out of
    // order.
    refreshBookCard(bookId) {
        if (!this.ui.library) {
            return;
        }
        const existing = this.ui.library.querySelector(`.book[data-book-id="${bookId}"]`);
        if (!existing) {
            // Not currently on screen -- nothing to update, and nothing to
            // disturb.
            return;
        }
        const book = (this.filteredBooks || []).find((b) => b.id === bookId)
            || (this.allBooks || []).find((b) => b.id === bookId);
        if (!book) {
            return;
        }
        existing.replaceWith(this.buildBookCard(book));
    },

    // Repoint one grid card's cover at the new image.
    //
    // The alternative is render(true), which clears the library and resets
    // currentIndex to 0 -- so every page the reader had scrolled through is
    // discarded and they land back at the top. Swapping the one <img> src
    // leaves the scroll position and the loaded pages exactly as they were.
    refreshBookCardCover(bookId) {
        if (!this.ui.library) {
            return;
        }
        const v = this.coverVersion[bookId] || 0;
        this.ui.library
            .querySelectorAll(`.book[data-book-id="${bookId}"] img`)
            .forEach((img) => {
                img.onerror = () => { img.onerror = null; img.src = App.COVER_PLACEHOLDER; };
                img.src = `/covers/${bookId}.jpg?v=${v}`;
            });
    },

    refreshReviewRowCover(bookId) {
        if (!this.ui.reviewList) {
            return;
        }
        const row = this.ui.reviewList.querySelector(`.review-row[data-book-id="${bookId}"]`);
        const img = row && row.querySelector('.review-cover');
        if (!img) {
            return;
        }
        img.onerror = () => { img.onerror = null; img.src = App.COVER_PLACEHOLDER; };
        img.src = `/covers/${bookId}.jpg?v=${this.coverVersion[bookId] || 0}`;
    },

    // Rescore without a button to disable, used after an applied cover change.
    async rescoreBookQuietly(id) {
        try {
            const response = await fetch(`/api/admin/review/${id}/rescore`, { method: 'POST' });
            if (!response.ok) {
                return;
            }
            this.applyRescoreToRow(id, await response.json());
            this.loadQualitySummary();
        } catch (err) {
            console.error(err);
        }
    },

    applyRescoreToRow(id, result) {
        const row = this.ui.reviewList.querySelector(`.review-row[data-book-id="${id}"]`);
        if (!row) {
            return;
        }

        const scoreEl = row.querySelector('.review-score');
        if (scoreEl) {
            const previous = Number(scoreEl.textContent.trim());
            scoreEl.textContent = result.quality;
            scoreEl.classList.remove('review-score-up', 'review-score-down');
            if (Number.isFinite(previous) && result.quality !== previous) {
                scoreEl.classList.add(result.quality > previous ? 'review-score-up' : 'review-score-down');
            }
            scoreEl.title = Number.isFinite(previous) && result.quality !== previous
                ? `Quality ${previous} -> ${result.quality}`
                : `Quality ${result.quality}`;
        }

        const flagsEl = row.querySelector('.review-flags');
        if (flagsEl) {
            flagsEl.innerHTML = String(result.review_flags || '')
                .split(',')
                .filter(Boolean)
                .map((f) => `<span class="review-flag">${this.escapeHTML(f)}</span>`)
                .join('');
        }

        // Keep the cached item in sync so re-rendering does not revert the score.
        const item = this.reviewItems.find((i) => String(i.book.id) === String(id));
        if (item) {
            item.quality = result.quality;
            item.review_flags = result.review_flags || '';
        }

        if (!result.review_flags) {
            row.classList.add('review-row-clear');
        } else {
            row.classList.remove('review-row-clear');
        }
    },

    findBookById(id) {
        const numeric = Number(id);
        return this.allBooks.find((b) => b.id === numeric)
            || (this.reviewItems.find((i) => i.book.id === numeric) || {}).book;
    },

    async startEnrichment(apply) {
        if (apply && !window.confirm(
            'Fill in missing metadata from Open Library and Google Books?\n\n' +
            'Only empty fields are filled, and only where the match is certain.\n' +
            'Uncertain matches are added to the review list instead.\n' +
            'Locked books are skipped. Your EPUB files are not modified.')) {
            return;
        }

        this.ui.reviewEnrichStatus.textContent = apply
            ? 'Filling missing metadata...'
            : 'Checking what could be filled in...';
        try {
            const response = await fetch(`/api/admin/enrich?apply=${apply}&limit=200`, { method: 'POST' });
            if (response.status === 429) {
                const secs = this.noteRateLimit(response, 'Metadata sources');
                this.ui.reviewEnrichStatus.textContent =
                    `Metadata sources are rate limiting us. Try again in ${secs}s.`;
                return;
            }
            if (!response.ok) {
                throw new Error(await response.text());
            }
            this.applyEnrichStatus(await response.json());
            this.startEnrichPolling();
        } catch (err) {
            console.error(err);
            this.ui.reviewEnrichStatus.textContent = `Enrichment failed: ${err.message}`;
        }
    },

    async upgradeCovers(apply) {
        if (apply && !window.confirm(
            'Replace poor covers with better artwork found online?\n\n' +
            'Only covers that are clearly better - bigger and correctly\n' +
            'book-shaped - are replaced.\n' +
            'This updates the cover cache, not your EPUB files.')) {
            return;
        }

        const buttons = [this.ui.reviewCovers, this.ui.reviewCoversApply];
        buttons.forEach((b) => { b.disabled = true; });
        this.ui.reviewEnrichStatus.textContent = apply
            ? 'Upgrading covers (this takes a moment)...'
            : 'Checking for better covers...';

        try {
            const response = await fetch(`/api/admin/covers/upgrade?apply=${apply}&limit=25`, { method: 'POST' });
            if (response.status === 429) {
                const secs = this.noteRateLimit(response, 'Cover art hosts');
                this.ui.reviewEnrichStatus.textContent =
                    `Cover sources are rate limiting us. Try again in ${secs}s.`;
                buttons.forEach((b) => { b.disabled = false; });
                return;
            }
            if (!response.ok) {
                throw new Error(await response.text());
            }
            const payload = await response.json();
            const verb = payload.dry_run ? 'could upgrade' : 'upgraded';
            const count = payload.dry_run
                ? payload.results.filter((r) => !r.rejected).length
                : payload.applied;
            (payload.rate_limits || []).forEach((n) => {
                this.showRateLimit(n.source, n.retry_after_seconds || 60);
            });
            this.ui.reviewEnrichStatus.textContent =
                `Covers: ${verb} ${count} of ${payload.examined} examined.`
                + (payload.notice ? ` | ${payload.notice}` : '');
            if (!payload.dry_run && payload.applied > 0) {
                payload.results.filter((r) => r.applied).forEach((r) => {
                    this.coverVersion[r.book_id] = (this.coverVersion[r.book_id] || 0) + 1;
                });
                this.render(true);
                this.loadQualitySummary();
            }
        } catch (err) {
            console.error(err);
            this.ui.reviewEnrichStatus.textContent = `Cover upgrade failed: ${err.message}`;
        } finally {
            buttons.forEach((b) => { b.disabled = false; });
        }
    },

    async syncEnrichStatus() {
        try {
            const response = await fetch('/api/admin/enrich/status');
            if (!response.ok) {
                return;
            }
            const status = await response.json();
            this.applyEnrichStatus(status);
            if (status.running) {
                this.startEnrichPolling();
            }
        } catch (err) {
            console.error(err);
        }
    },

    applyEnrichStatus(status) {
        if (!status || !status.phase) {
            this.ui.reviewEnrichStatus.textContent = '';
            return;
        }
        const mode = status.dry_run ? 'preview' : 'filling';
        const notice = status.notice ? ` | ${status.notice}` : '';
        // A throttled sweep raises the banner, so the user sees why its
        // numbers are low without reading the log.
        (status.rate_notices || []).forEach((n) => {
            this.showRateLimit(n.source, n.retry_after_seconds || 60);
        });
        const limited = status.rate_limited ? ` | rate limited ${status.rate_limited}` : '';
        if (status.running) {
            this.ui.reviewEnrichStatus.textContent =
                `${mode}: ${status.processed}/${status.total} | applied ${status.applied}`
                + ` | review ${status.queued_for_review}${limited}${notice}`;
            return;
        }
        this.stopEnrichPolling();
        if (status.error) {
            this.ui.reviewEnrichStatus.textContent = `Failed: ${status.error}`;
            return;
        }
        if (status.phase === 'complete') {
            const verb = status.dry_run ? 'could fill' : 'filled';
            this.ui.reviewEnrichStatus.textContent =
                `${mode} complete: ${verb} ${status.applied}, ${status.queued_for_review} queued, ${status.no_match} no match${notice}`;
            this.loadQualitySummary();
            this.loadReviewQueue();
        }
    },

    startEnrichPolling() {
        this.stopEnrichPolling();
        this.enrichPollTimer = window.setInterval(() => this.syncEnrichStatus(), 2000);
    },

    stopEnrichPolling() {
        if (this.enrichPollTimer) {
            window.clearInterval(this.enrichPollTimer);
            this.enrichPollTimer = null;
        }
    },

    escapeHTML(value) {
        return String(value)
            .replaceAll('&', '&amp;')
            .replaceAll('<', '&lt;')
            .replaceAll('>', '&gt;')
            .replaceAll('"', '&quot;')
            .replaceAll("'", '&#39;');
    },

    formatDateTime(value) {
        if (!value) {
            return '-';
        }
        const date = new Date(value);
        if (Number.isNaN(date.getTime())) {
            return String(value);
        }
        return date.toLocaleString();
    }
};

App.init();
