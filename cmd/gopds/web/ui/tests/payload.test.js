/* SPDX-License-Identifier: MIT */

// What the metadata editor puts on the wire, checked against the real app.js
// rather than against a reading of it.
//
// This exists because the editor is how a person actually damages a library.
// It used to submit all ten fields on every save, which made a blank input
// indistinguishable from a deliberate erasure; with the server now honouring
// an explicit "" as a clear, that would have been a delete committed by our
// own UI. Everything below is about what is NOT sent.
//
//   node cmd/gopds/web/ui/tests/payload.test.js .
const fs = require('fs'), vm = require('vm'), path = require('path');
const repo = process.argv[2] || '.';
const src = fs.readFileSync(path.join(repo, 'cmd/gopds/web/ui/app.js'), 'utf8')
    .replace(/\nApp\.init\(\);\s*$/, '\n');

const sandbox = {
    document: { addEventListener(){}, getElementById(){ return null }, querySelectorAll(){ return [] },
                querySelector(){ return null }, createElement(){ return {classList:{add(){},remove(){}},dataset:{},style:{},appendChild(){}} },
                body: {classList:{add(){},remove(){}}} },
    window: { addEventListener(){}, location:{search:'',href:''}, localStorage:{getItem(){return null},setItem(){}} },
    fetch: async () => ({ ok:false, status:0, text: async()=> '' }),
    console, URLSearchParams, Date, Math, JSON, setTimeout, clearTimeout, Array, Object, String, Number, Boolean, RegExp,
};
sandbox.globalThis = sandbox;
vm.createContext(sandbox);
vm.runInContext(src + '\n;globalThis.__App = App; globalThis.__FIELDS = FIELDS;', sandbox);
const App = sandbox.__App, FIELDS = sandbox.__FIELDS;

let failed = 0;
const check = (name, cond, detail) => {
    console.log(`${cond ? 'PASS' : 'FAIL'}  ${name}${cond ? '' : '  <-- ' + detail}`);
    if (!cond) failed++;
};

async function main() {
// Minimal stand-in for the modal's inputs.
App.ui = { fieldInputs: {} };
FIELDS.forEach((f) => { App.ui.fieldInputs[f.key] = { value: '' }; });

const fromFile = {
    title: 'Dragonflight', author: 'Anne McCaffrey', language: 'en',
    identifier: 'urn:isbn:9780345335463', publisher: 'Del Rey', date: '1968-07-01',
    series: '', series_index: '', subjects: ['Fantasy', 'Dragons'],
    description: 'A dragonrider of Pern.',
};

let failed = 0;
const check = (name, cond, detail) => {
    console.log(`${cond ? 'PASS' : 'FAIL'}  ${name}${cond ? '' : '  <-- ' + detail}`);
    if (!cond) failed++;
};

// 1. open the modal on a real record, change nothing, save.
App.fillLocalFields(fromFile);
let payload = App.collectLocalFields();
check('untouched form sends nothing at all', Object.keys(payload).length === 0, JSON.stringify(payload));

// 2. the user types a series and nothing else -- the exact edit the user asked about.
App.ui.fieldInputs.series.value = 'Pern';
App.ui.fieldInputs.series_index.value = '1';
payload = App.collectLocalFields();
check('a series edit sends only series fields',
    JSON.stringify(Object.keys(payload).sort()) === '["series","series_index"]', JSON.stringify(payload));
check('  and never an empty description', !('description' in payload), JSON.stringify(payload));

// 3. blank fields that were blank in the file are not sent as deliberate clears.
App.fillLocalFields({ title: 'Untitled Book' });   // a sparse EPUB: everything else blank
App.ui.fieldInputs.title.value = 'A Better Title';
payload = App.collectLocalFields();
check('a sparse record sends no empty-string clears',
    JSON.stringify(payload) === '{"title":"A Better Title"}', JSON.stringify(payload));

// 4. a field the user genuinely empties IS sent as a clear.
App.fillLocalFields(fromFile);
App.ui.fieldInputs.publisher.value = '';
payload = App.collectLocalFields();
check('a field the user empties is sent as ""', payload.publisher === '' && Object.keys(payload).length === 1,
    JSON.stringify(payload));

// 5. subjects edited -> sent as a list; subjects untouched -> absent.
App.fillLocalFields(fromFile);
App.ui.fieldInputs.subjects.value = 'Fantasy';
payload = App.collectLocalFields();
check('pruning subjects sends the shorter list',
    JSON.stringify(payload) === '{"subjects":["Fantasy"]}', JSON.stringify(payload));

// 6. co-authors: the box shows every contributor, and an edit speaks for the list.
App.fillLocalFields({ title: 'Flare', author: 'Roger Zelazny',
                      authors: ['Roger Zelazny', 'Tomas T. Thomas'] });
check('the author box shows both authors',
    App.ui.fieldInputs.author.value === 'Roger Zelazny; Tomas T. Thomas', App.ui.fieldInputs.author.value);
payload = App.collectLocalFields();
check('  and an untouched co-authored book still sends nothing',
    Object.keys(payload).length === 0, JSON.stringify(payload));

App.ui.fieldInputs.author.value = 'Roger Joseph Zelazny; Tomas T. Thomas';
payload = App.collectLocalFields();
check('renaming the primary author sends the whole list',
    JSON.stringify(payload) === '{"authors":["Roger Joseph Zelazny","Tomas T. Thomas"]}', JSON.stringify(payload));

// Deleting a co-author has to be expressible -- a lone `author` would only
// rewrite the primary element and leave the other one in the file.
App.fillLocalFields({ title: 'Flare', author: 'Roger Zelazny',
                      authors: ['Roger Zelazny', 'Tomas T. Thomas'] });
App.ui.fieldInputs.author.value = 'Roger Zelazny';
payload = App.collectLocalFields();
check('dropping a co-author sends a one-name list, not a bare author',
    JSON.stringify(payload) === '{"authors":["Roger Zelazny"]}', JSON.stringify(payload));

// A single-author book keeps sending the simple field.
App.fillLocalFields(fromFile);
App.ui.fieldInputs.author.value = 'Anne Inez McCaffrey';
payload = App.collectLocalFields();
check('a single-author book sends author, not a list',
    JSON.stringify(payload) === '{"author":"Anne Inez McCaffrey"}', JSON.stringify(payload));

// Adding a co-author to a single-author book.
App.fillLocalFields(fromFile);
App.ui.fieldInputs.author.value = 'Anne McCaffrey; Todd McCaffrey';
payload = App.collectLocalFields();
check('adding a co-author sends both names',
    JSON.stringify(payload) === '{"authors":["Anne McCaffrey","Todd McCaffrey"]}', JSON.stringify(payload));

// 7. a lookup result carries every author it named, into the box.
App.selectedOpenLibrary = { title: 'The Last Theorem', author: 'Arthur C. Clarke',
                            authors: ['Arthur C. Clarke', 'Frederik Pohl'], source: 'openlibrary:search' };
App.ui.modal = { querySelector: () => null };
App.ui.modalStatus = { textContent: '' };
App.fillLocalFields({ title: 'The Last Theorem', author: 'Arthur C. Clarke', authors: ['Arthur C. Clarke'] });
App.applyRemoteField('author');
check('applying a two-author lookup result brings both across',
    App.ui.fieldInputs.author.value === 'Arthur C. Clarke; Frederik Pohl', App.ui.fieldInputs.author.value);
payload = App.collectLocalFields();
check('  and saving it writes both as dc:creator',
    JSON.stringify(payload) === '{"authors":["Arthur C. Clarke","Frederik Pohl"]}', JSON.stringify(payload));

// 8. "Define Series by Hand" must ask for the author's shelf, and must work
//    when Wikidata is rate-limited -- that path needs no upstream at all.
App.ui.fieldInputs.title.value = 'A Beautiful Friendship';
App.ui.fieldInputs.author.value = 'David Weber';
App.modalBookId = 948;
App.ui.seriesResults = { innerHTML: '' };
App.ui.seriesStatus = { textContent: '' };
App.ui.seriesFind = { disabled: false };
App.ui.seriesAuthorShelf = { disabled: false };
App.rateLimit = { wikidata: { until: Date.now ? 0 : 0 } };
let askedFor = null;
sandbox.fetch = async (url) => {
    askedFor = url;
    return { ok: true, status: 200, json: async () => ({ book_id: 948, series: [] }) };
};
// Pretend Wikidata is held: the hand-built path must not be blocked by it.
App.wikidataHeld = () => true;
await App.findSeriesBooks({ authorShelf: true });
check('the hand-built path asks for the author shelf',
    !!askedFor && askedFor.includes('author_shelf=true'), String(askedFor));
check('  and is not blocked by a Wikidata rate limit', askedFor !== null, 'it never issued the request');

askedFor = null;
await App.findSeriesBooks();
check('the normal lookup does NOT ask for the author shelf, and respects the hold',
    askedFor === null, String(askedFor));

// 9. a failed live load must not be saveable at all.
App.modalFieldsLoaded = false;
App.loadedFields = {};
App.auth = { authenticated: true };
App.modalBookId = 7;
let status = '';
App.ui.modalStatus = { set textContent(v) { status = v; }, get textContent() { return status; } };
App.ui.modalSave = { disabled: false };
let wrote = false;
sandbox.fetch = async () => { wrote = true; return { ok: true, status: 200, json: async () => ({}) }; };
App.handleMetadataSubmit({ preventDefault() {} });
check('a form whose live load failed cannot be saved', !wrote, 'it issued a write');
check('  and says why', /never loaded/i.test(status), status);


}

main().then(() => {
console.log(failed ? `\n${failed} FAILURE(S)` : '\nall UI payload checks pass');
process.exit(failed ? 1 : 0);

}).catch((e) => { console.error(e); process.exit(1); });
