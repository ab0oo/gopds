# GoPDS

Obligatory screenshot for the reddit trolls:
<img width="1387" height="1162" alt="image" src="https://github.com/user-attachments/assets/a669e9cd-6161-46a5-955a-a2ab68944b17" />

> [!WARNING]
> **Earlier releases of GoPDS damaged EPUB files. I'm sorry.**
>
> Every release up to and including **v0.1.0** had two bugs in the code that writes EPUBs.
> If GoPDS ever edited a book's metadata or cover in your library, that book is probably affected.
> Your text, metadata and covers are still there, and this release fixes both bugs.
> It can also repair the damage, but only when you tell it to.
> On startup GoPDS checks your library **without changing anything**, and if it finds damage
> an admin sees a banner with the details and a **Repair** button.
> See [Repairing damage from earlier releases](#repairing-damage-from-earlier-releases).
> Please back up your library before repairing, and consider checking it with
> [EPUBCheck](#check-your-books-yourself-recommended) before and after.

GoPDS is a lightweight OPDS server for EPUB libraries, with a web UI for live metadata and cover editing.

It builds to a single static binary (pure-Go SQLite, no CGO) and ships as a ~21MB container image.

## Repairing damage from earlier releases

This is the part of the README I least wanted to write. You trusted GoPDS with your
library, and every release up to and including v0.1.0 changed some of your files in ways it
never should have. That's on me, not on you, and I'm sorry. Here is exactly what happened
and what the repair does, so you can decide for yourself.

### What went wrong

1. **A damaged `mimetype` header.**
   - Any time GoPDS wrote to an EPUB (a metadata edit, applying an enrichment proposal, a
     cover write, a series update), it re-created every entry in the zip. Go's zip library
     adds a timestamp field to each entry it creates that way.
   - On the `mimetype` entry, the EPUB standard forbids any extra field. A book edited five
     times carries five of them.
   - Most reading apps don't mind. Strict ones, and EPUBCheck (`PKG-005`), reject the file.
   - In the maintainer's own library of about 3,800 books, 1,253 were affected.
2. **A broken cover page.** This came from the web UI's "write cover to EPUB" option, which
   rebuilt the book around a new `cover.jpg`:
   - It deleted the book's original cover image, but the book's own cover or title page still
     pointed at that image. The result was a missing picture (EPUBCheck `RSC-007`), and in some
     books an image still listed in the contents but no longer present.
   - It also gave EPUB 2 books an EPUB 3 attribute (`properties="cover-image"`) that EPUB 2
     does not allow.
   - In the same library, 96 books had a broken cover page and 106 had the attribute.

Both bugs are fixed in this release:
- Every entry GoPDS doesn't change is now copied byte for byte.
- Cover writes overwrite the existing cover image in place, so nothing is deleted or renamed.
- These changes were tested against copies of real library books, checked with EPUBCheck
  before and after.

### What the repair does

At startup GoPDS reads every EPUB under `BOOK_PATH` and **changes nothing**. If it finds
damage, it logs a `[repair]` line with the counts, and a logged-in admin sees a banner listing
every affected book. Nothing is written until the admin presses **Repair** and confirms.

The repair only undoes damage it can attribute to the bugs above:

| Problem | Repair | Applied only when |
|---|---|---|
| Damaged `mimetype` header | Rewritten stored, with no extra field, still first in the zip | The extra data is nothing but the timestamp fields Go's zip writer adds. Fields written by other tools are left alone. |
| Broken cover page | The image reference is pointed at the `cover.jpg` GoPDS put in place | The book carries the old cover writer's exact signature (its `cover-image` manifest item and `<meta name="cover">`), and the missing image is one that writer deleted |
| Deleted image still listed | Its manifest entry is removed | Same signature, and the image is missing from the file |
| EPUB 2 attribute | `properties="cover-image"` is removed from that one item | Same signature, and the package is EPUB 2 |

Guarantees for every book the repair touches:
- Everything else in the file is copied byte for byte.
- The new file is written next to the old one and swapped in only after it passes the same
  check that guards every GoPDS write.
- Running the repair a second time finds nothing to do.
- Broken images GoPDS cannot show it caused are listed in the banner and **left alone**.

Before release, the repair was run on copies of 500 affected books from a real library:
- Every change matched what the check had planned.
- Everything else was identical to the original.
- A second pass found nothing to do.
- EPUBCheck, run on every one of those books before and after:
  - `PKG-005` fell from 483 to 0.
  - Missing-file errors (`RSC-001`, `RSC-007`) fell from 346 to 244; what remains is unrelated
    damage from the books' own publishers or converters.
  - 53 books came out fully valid, against none before.
  - No book gained an error.

### Before you repair

- **Back up your library.** The repair is careful, but these are your files, and after this
  you have every reason to want a copy.
- The repair runs one book at a time. Each book is written to a temporary file and swapped in
  whole, so a reader never sees a half-written book.
  - It won't start while a rescan or rebuild you started is running.
  - Repaired books aren't re-indexed afterwards: nothing gopds stores about them changes, and
    their review state is kept.
  - GoPDS needs write access to the book files, the same access it needs to edit metadata.
- Without the web UI:
  - `GET /api/admin/repair` returns what the check found.
  - `POST /api/admin/repair/check` runs the check again.
  - `POST /api/admin/repair/apply` with `{"confirm": true}` repairs every affected book. Add
    `"paths": [...]`, relative to `BOOK_PATH`, to repair only some of them.

### Check your books yourself (recommended)

You shouldn't have to take GoPDS's word for it, and after this I wouldn't blame you. We
recommend checking your library with [EPUBCheck](https://www.w3.org/publishing/epubcheck/),
the W3C's official EPUB validator, before and after repairing. Any other validator you trust
works too; Calibre's editor, for example, has *Tools → Check book*.

**Install EPUBCheck.** It needs Java.
- **Debian / Ubuntu:** `sudo apt install epubcheck`
- **macOS (Homebrew):** `brew install epubcheck`
- **Anywhere else:** download the latest release zip from
  <https://github.com/w3c/epubcheck/releases>, unzip it, and run it as
  `java -jar /path/to/epubcheck.jar` wherever the commands below say `epubcheck`.

**Check one book:**

```sh
epubcheck "/books/Author/Title/Title.epub"
```

It prints each problem as `ERROR(CODE)` or `WARNING(CODE)` and ends with a summary. The
codes these bugs cause are:

| Code | Meaning |
|---|---|
| `PKG-005` | Extra field on the `mimetype` entry (the header bug) |
| `RSC-007` | A page refers to a file that isn't in the book (the broken cover page) |
| `RSC-001` | The contents list a file that isn't in the book (a deleted image still listed) |
| `RSC-005` | Includes the EPUB 3 attribute in an EPUB 2 book, among other schema errors |

**Check a whole library**, one line per book with its error codes, and compare the results
before and after a repair:

```sh
# bash. Set LIB to your BOOK_PATH as seen from this machine.
LIB=/books
check() {
  find "$LIB" -iname '*.epub' -print0 | sort -z | while IFS= read -r -d '' f; do
    codes=$(epubcheck "$f" 2>&1 | grep -oE '^(ERROR|FATAL)\([A-Z]+-[0-9]+\)' | sort | uniq -c | tr -s ' ' | tr '\n' ' ')
    printf '%s\t%s\n' "${f#$LIB/}" "$codes"
  done
}
check > epubcheck-before.tsv     # before pressing Repair
# ... repair in the GoPDS web UI ...
check > epubcheck-after.tsv
diff epubcheck-before.tsv epubcheck-after.tsv
```

On a large library this takes a while, roughly a second or two per book. Running it on a
copy, or only on the books the banner lists, is quicker. What you should see:
- `PKG-005`, and `RSC-007`/`RSC-001` on repaired cover pages, disappear from the "after" file.
- No book gains an error it didn't have before.

Many retail and older EPUBs carry other errors from their publisher or converter. Those are
expected, and GoPDS doesn't touch them. If any book shows a **new** error after repair,
please open an issue and include that book's EPUBCheck output.

If the repair refuses a book, or anything about it looks wrong, please open an issue. I'd
much rather hear about it than have it happen quietly.

## Current Capabilities

- OPDS catalog serving with large-library navigation:
  - Root OPDS navigation feed at `/opds`
  - Author-range browsing (`authors=a`, `authors=a-d`) with pagination
  - Series browsing at `/opds/series`
  - Category/subcategory browsing at `/opds/categories`
- Public book access:
  - OPDS feeds
  - JSON list (`/api/books`)
  - Book downloads (`/download/{id}`), named `Author - Title.epub` from the book's
    metadata rather than the server's filename
  - Email Book: send a book to a Kindle's Send to Kindle address, when SMTP is configured
- Upstream rate limits are detected on every source, backed off with escalating
  waits, and reported to the caller as 429 with `Retry-After` -- never as an
  empty result. See [Upstream Rate Limits](#upstream-rate-limits).
- Every EPUB write is checked against the file it replaces and **refused** if it
  would destroy metadata, so a writer bug cannot quietly degrade a library. See
  [Refusing a damaging write](#refusing-a-damaging-write).
- Named books can be re-read without walking the library, and an external
  importer can drive it over a webhook -- including keeping a book's id across a
  rename. See
  [Keeping in step with an external importer](#keeping-in-step-with-an-external-importer).
- **Series is written as an EPUB 3.3 collection, never as a Calibre field.**

  ```xml
  <meta property="belongs-to-collection" id="…">The Stormlight Archive</meta>
  <meta refines="#…" property="collection-type">series</meta>
  <meta refines="#…" property="group-position">3</meta>
  ```

  `<meta name="calibre:series">` is one reader's private convention, not part
  of any specification, and gopds used to write it. It is still **read** --
  847 books in one library carry only those fields -- and it is never written
  and never removed: what is already in your file is yours. An existing
  collection keeps its id, because `<meta refines="#id">` points at it. The
  standard field wins on read, since it is the only one written; otherwise an
  edit would vanish behind a stale Calibre value. The same rule holds for sort
  names: gopds maintains `opf:file-as` and the EPUB 3 `file-as` refinement and
  leaves `calibre:title_sort` alone.
- Series lookup from two sources:
  - **Wikidata**, asking both directions of the link. Membership is recorded as
    `P179` on the book or `P527` on the series and the two are not kept
    reciprocal, so asking only for `P179` missed series that are plainly there
    -- David Weber's Safehold among them. A suggestion is only offered when an
    author matches on the book or the series, or when Wikidata classifies the
    series as a book series; a title search otherwise returns television
    seasons and, for *Bones*, a bouillon.
  - **The books' own names.** `GET /api/admin/series/from-names` reports every
    series the library's filenames imply, grouped and in reading order, and
    writes nothing. Of 2,654 books with no series recorded in one library, 171
    name one themselves: `[Lucky's Marines 01]`, `(Dragonriders of Pern - 2)`,
    `The History of Middle-earth Vol-7`, `Zodiac Academy 6:`. Every pattern
    requires the name and the number to be structurally separated, because a
    wrong series written across a shelf is worse than none -- `1920:
    America's Great War` and `Stone Cold (161)` are left alone.
- Authenticated admin editing:
  - Live EPUB metadata edit/write via `PUT` or `PATCH`, both of which touch
    only the fields you send
  - Co-authors are shown and editable: the author box holds the whole
    contributor list, semicolon-separated, and metadata lookups bring across
    every author the source names rather than just the first
  - Repeated metadata fields are preserved: co-authors and secondary
    identifiers survive an edit to the primary one
  - Every write can be previewed with `"dry_run": true`, and every write
    reports exactly which fields changed
  - Open Library + Google Books compare/apply workflow
  - Series tagging: look one book up on Wikidata, then write the series name and
    each volume's index to every matching book in the library after review
  - Series cleanup: from one book, fix every book of its series at once --
    titles lose `Xanth 03 - ` style prefixes and take Wikidata's spelling,
    authors are checked against Wikidata, and series name and number are written
    into each EPUB. Changes are previewed per book and written only for the books
    you check; co-authors and other contributors are left alone
  - Cover candidate selection and apply, from inside the EPUB or from online sources
  - Optional write selected cover into EPUB (`write_to_epub`)
  - Stored enrichment proposals, inspectable per book and applicable field by
    field long after the run that produced them
  - A machine-readable capability document describing what each endpoint writes
  - Rebuild/rescan controls
- Cover behavior:
  - Cache cover writes to `data/covers/{id}.jpg` under the working directory
    (`/app/data/covers` in the container), regardless of `DB_PATH`
  - When writing to EPUB, also writes sibling `cover.jpg` next to the EPUB file
  - Writing a cover to an EPUB overwrites its declared cover image in place (same path and format); a book with no declared cover gets one added, and one whose cover is a GIF or SVG is refused rather than reshaped
  - EPUB rewrites are atomic (temp file plus rename) and keep the original
    file's permission bits
- Scanner modes:
  - Incremental rescan (changed/new books only, based on file mod time)
  - A book that moves keeps its id. Review state, locks and download links
    all hang off the book id, so a file found at a new path is matched back to
    its existing row rather than indexed as a new book -- whether the whole
    library moved to a different mount or an author folder was renamed
    underneath it. The match needs at least the book's own directory and
    filename to agree, needs to be unambiguous, and needs the old file to be
    genuinely gone; a copy left in place gets its own row, and several
    candidates mean the file is indexed as new rather than guessed at. A
    wrong relink would put one book's history on another.
  - Neither a rescan nor a forced rescan removes rows for books whose files
    are gone. Only `POST /api/admin/rebuild` prunes, and it clears and
    re-derives the cover cache at the same time. If you delete books from the
    library, a rescan will still list them.
  - Forced rescan (`?force=true`): re-reads and rescores every book while
    leaving the cover cache in place
  - Full rebuild (re-read every book + clear cover cache + remove books whose files
    are gone). Book IDs are kept, so review decisions, locks and download links
    survive. A rebuild whose scan finds no books at all removes nothing, so an
    unmounted library cannot wipe the index
  - Each book also records its path relative to `BOOK_PATH`. If the library is
    mounted somewhere else, or `BOOK_PATH` changes, books are matched back to their
    existing entries by that relative path and keep their IDs. Files moved to a
    different folder *within* the library are treated as new books

## Configuration

All configuration is via environment variables.

| Variable | Default | Purpose |
| --- | --- | --- |
| `BOOK_PATH` | `./books` | Root of the EPUB library. |
| `DB_PATH` | `./data/gopds.db` | SQLite cache location. Parent directories are created automatically. **Back up and move the whole `data/` directory, not just the `.db` file** -- see [The data directory](#the-data-directory). |
| `ADMIN_USERNAME` | `admin` | Admin username. |
| `ADMIN_PASSWORD` | *(none)* | Required for authenticated features. If empty, all admin endpoints return 401. |
| `CATEGORY_SOURCE` | `none` | How categories are derived: `path`, `subject`, `auto`, or `none`. See below. |
| `ONLINE_COVER_MIN_WIDTH` | `300` | Online cover candidates narrower than this are discarded. Wikipedia covers use a floor of 200, since fair-use images there are small. |
| `ONLINE_COVER_MIN_HEIGHT` | `420` | Online cover candidates shorter than this are discarded. Wikipedia covers use a floor of 300. |
| `ENRICH_RATE_MS` | `1000` | Milliseconds between upstream lookups during background enrichment. |
| `ENRICH_HTTP_TIMEOUT_MS` | `15000` | How long a single upstream lookup may take before it is abandoned as inconclusive. A timeout is never recorded as "no match". |
| `WEBHOOK_TOKEN` | *(none)* | Shared secret for `POST /api/admin/webhook/importer`. While unset, that endpoint refuses every request. |
| `WEBHOOK_CURATE` | `on` | Whether an import or upgrade reported by the webhook is also curated: looked up upstream, with gaps in its metadata and a flagged cover fixed inside the EPUB. `off` keeps the webhook to indexing. |
| `GOOGLE_BOOKS_API_KEY` | *(none)* | Optional Google Books API key. Without one, lookups share Google's small anonymous quota. |
| `SMTP_SERVER` | *(none)* | SMTP server for Email Book. Email Book appears only when `SMTP_SERVER`, `SMTP_PORT`, `SMTP_USER` and `SMTP_PASS` are all set. |
| `SMTP_PORT` | *(none)* | SMTP port. `465` uses implicit TLS; other ports use STARTTLS when offered. |
| `SMTP_USER` | *(none)* | SMTP login. |
| `SMTP_PASS` | *(none)* | SMTP password. Never sent over an unencrypted connection, except to a server on localhost. |
| `SMTP_FROM` | `SMTP_USER` | Sender address, for providers whose login is not an email address. |
| `EMAIL_ALLOWED_DOMAINS` | `kindle.com,free.kindle.com,kindle.cn` | Recipient domains Email Book accepts, comma-separated. `*` allows any address. |
| `LISTEN_ADDR` | `:8880` | Address the HTTP server binds to. |

The server listens on port `8880` by default (see `LISTEN_ADDR`).

### What gopds reads, and in what order

gopds reads two things: **the metadata inside each EPUB, and the names of the
files and folders around it.** Nothing else. It does not require a metadata
server, it does not read another application's database, and it will not stop
working because a service it never needed is down. External lookups --
Wikidata, Wikipedia, OpenLibrary, Google Books -- are only ever consulted when
you ask for one, they only ever *propose*, and nothing is written without you
applying it.

**The file's own metadata wins.** Everything below is what happens when the
metadata is absent, or when the question is one metadata does not answer:

| decision | metadata | what the layout contributes |
| --- | --- | --- |
| title | `dc:title`, or the element refined as `title-type: main` | nothing; a title parsed out of a filename is only used when there is no usable metadata at all |
| author | `dc:creator` | when a file names no author, one is taken from an `<Author>/<Title>/book.epub` layout rather than left blank |
| series | the EPUB 3 collection, then `calibre:series` | when neither is present, a series the filename names is **proposed** for review -- never written on its own |
| cover | the image the package document declares, then the best image inside the book | a sibling `cover.jpg` is used only when it beats the book's own artwork, and never against an explicit declaration |
| category | `dc:subject` | `CATEGORY_SOURCE=path` derives it from the folders instead; `auto` falls back to them |
| identity | -- | a book that moves is recognised by its trailing path segments, so it keeps its id |

So the layout matters, but only as a fallback and only where it is written down
here. It is a convenience for libraries that are organised that way, not a
requirement: a flat directory of EPUBs with good metadata indexes perfectly
well, and a beautifully organised tree of files with empty metadata will lean
on the layout for everything it can.

### Category sources

`CATEGORY_SOURCE` selects how each book's category and subcategory are determined during a scan:

- `path` — derived from directory layout under `BOOK_PATH`:
  - category = first folder under `BOOK_PATH`
  - subcategory = second folder under `BOOK_PATH` (optional)
- `subject` — derived from the EPUB's `dc:subject` metadata. Hierarchical subjects
  (`Fiction > Science Fiction`, `Fiction/Science Fiction`) are split into category and
  subcategory; otherwise the first two subjects are used.
- `auto` — try `subject` first, fall back to `path` when the EPUB has no usable subjects.
- `none` — no categories. The "Browse by Category" entry is omitted from the OPDS root.

Two older boolean toggles are still honored for backward compatibility, but only when
`CATEGORY_SOURCE` is unset: `CATEGORY_FROM_SUBJECT` (checked first) and `CATEGORY_FROM_PATH`.
Both accept `1`, `true`, `yes`, or `on`. New deployments should use `CATEGORY_SOURCE`.

### Example `docker-compose.yaml`

```yaml
services:
  gopds:
    image: ghcr.io/ab0oo/gopds:latest
    container_name: gopds
    user: "1000:1000" # Must own the book library if you want metadata/cover writes
    ports:
      - "8880:8880"
    environment:
      - BOOK_PATH=/app/books
      - DB_PATH=/app/data/gopds.db
      - CATEGORY_SOURCE=subject
      - ADMIN_USERNAME=admin
      - ADMIN_PASSWORD=${GOPDS_ADMIN_PASSWORD:?set this in a .env file}
      - GOOGLE_BOOKS_API_KEY=${GOOGLE_BOOKS_API_KEY:-} # optional
      - SMTP_SERVER=${SMTP_SERVER:-}                     # optional, enables Email Book
      - SMTP_PORT=${SMTP_PORT:-587}
      - SMTP_USER=${SMTP_USER:-}
      - SMTP_PASS=${SMTP_PASS:-}
    volumes:
      - /path/to/books:/app/books
      - /path/to/gopds-data:/app/data
    restart: unless-stopped
```

Important:

- The data volume must be writable by the container user, and must **not** live on
  `tmpfs` (e.g. under `/var/run`), or the index and cover cache are lost on every reboot.
  A missing-but-creatable directory is fine; an unwritable one fails at startup with
  `unable to open database file`.
- Mount the data volume at `/app/data`. The cover cache always lives in `data/covers`
  under the working directory (`/app`), even if `DB_PATH` points elsewhere.
- If you want EPUB metadata/cover writes, the books volume must be writable too.
- If `ADMIN_PASSWORD` is empty, admin-protected editing features are unavailable.

## The data directory

`data/` holds two things, and they belong together:

```
data/gopds.db      the catalogue: book rows, quality scores, review flags,
                   locks, enrichment proposals
data/covers/       the cover cache: one extracted JPEG per book id
```

**Copying or restoring only `gopds.db` produces a library that looks broken and
is not.** The catalogue is complete, every book is listed and downloadable, but
the covers are gone -- and because the catalogue says every book has already
been scanned, an incremental scan skips them all and never re-extracts any
artwork. On a 3,836-book library this served 70 covers and left the rest blank.

The cache is **derived data**: every cover came out of an EPUB that is still in
the library. It does not need backing up, and losing it costs only the time to
rebuild:

```bash
curl -b cookies .../api/admin/covers/cache          # books / cached / missing
curl -b cookies -X POST .../api/admin/covers/fill   # extract the missing ones
```

`covers/fill` touches only books with no cached cover and never overwrites one
that exists. It writes the cache and never a book, so unlike anything that
edits a package document it is safe to run whenever. A startup warning now
reports a cache that has plainly gone missing rather than leaving it to be
noticed in the interface.

The catalogue is the part worth backing up, and at a few megabytes it is cheap
to snapshot often. Keep that copy on a different filesystem from the library
itself -- a backup on the same volume protects against software and not against
hardware.

## OPDS Endpoints

- `GET /opds`
  - OPDS root navigation feed.
- `GET /opds?authors=a`
- `GET /opds?authors=a-d&page=1&limit=100`
  - Author-range acquisition feeds (paginated). `authors=other` covers non-alphabetic
    authors. `limit` defaults to 100 and is capped at 250.
- `GET /opds/authors`
  - Same behavior as `/opds`; accepts the same `authors` selector.
- `GET /opds/categories`
- `GET /opds/categories?category=Fiction`
- `GET /opds/categories?category=Fiction&subcategory=SciFi&page=1&limit=100`
  - Category/subcategory navigation + acquisition feeds.
- `GET /opds/series`
- `GET /opds/series?series=Xanth&page=1&limit=100`
  - Series navigation feed, and each series' books in series order.

`GET /` serves the OPDS catalog to OPDS clients and the HTML UI to browsers, based on the
`Accept` header. Append `?opds=1` to force the catalog.

## Public vs Authenticated API

Public:

- `GET /opds`
- `GET /opds/authors`
- `GET /opds/categories`
- `GET /opds/series`
- `GET /api/books`
- `GET /covers/{id}.jpg`
- `GET /download/{id}`
- `GET /api/email/status`
- `POST /api/books/{id}/email`
- `GET /api/openlibrary/search`

Auth/session:

- `GET /api/auth/status`
- `POST /api/auth/login`
- `POST /api/auth/logout`

Admin-protected:

- `GET /api/books/{id}/metadata/live`
- `PUT /api/books/{id}/metadata`
- `PATCH /api/books/{id}/metadata`
- `GET /api/books/{id}/proposals`
- `GET /api/books/{id}/covers/candidates`
- `GET /api/books/{id}/covers/online`
- `GET /api/books/{id}/covers/candidates/{key}`
- `PUT /api/books/{id}/cover`
- `GET /api/books/{id}/series/lookup`
- `POST /api/admin/series/apply`
- `GET /api/books/{id}/series/cleanup`
- `POST /api/admin/series/cleanup/apply`
- `POST /api/admin/rescan`
- `POST /api/admin/rebuild`
- `GET /api/admin/rebuild/status`
- `GET /api/admin/quality`
- `GET /api/admin/quality/queue`
- `POST /api/admin/covers/upgrade`
- `POST /api/admin/enrich`
- `POST /api/admin/enrich/stop`
- `GET /api/admin/enrich/status`
- `GET /api/admin/enrich/proposals`
- `GET /api/admin/proposals`
- `POST /api/admin/enrich/apply`
- `GET /api/admin/capabilities`
- `GET /api/admin/rate-limits`
- `GET /api/admin/review`
- `POST /api/admin/review/{id}/resolve`
- `PUT /api/admin/review/{id}/lock`
- `POST /api/admin/review/{id}/rescore`

Sessions are held in memory with a 12-hour TTL and delivered as an `HttpOnly` cookie.
They do not survive a server restart.

## Metadata Quality

Every scan scores each book 0-100 on metadata completeness (description, cover
size, author form, category, identifier, series) and records the result in a
`book_enrichment` table kept separate from `books` and keyed by book ID, which
stays stable across rescans, rebuilds and library moves. That table also holds
each book's `attempted_at` stamp, and a third table, `enrich_proposals`, holds
what upstream lookups have suggested. Both are created and migrated on startup,
so upgrading in place needs no manual step.

Two cleanup layers build on that score:

**Deterministic normalization** runs on every scan with no network access. Its
job is to make one person one shelf, and to keep everything that is not a title
out of the title field.

*Author names.* `Last, First` becomes `First Last`, and ALL-CAPS and
all-lowercase names are repaired. Initials are reduced to one form, so `JRR
Tolkien`, `J.R.R. Tolkien`, `J R R Tolkien` and `J. R. R. Tolkien` resolve to a
single author shelf instead of four. `Mc` names are capitalized (`mcdonald` to
`McDonald`) while `Mac` names are deliberately left alone, because `MacArthur`
is not `McArthur`. Name particles (`van`, `von`, `de`, `della`, `ibn`) keep their
lowercase form, and roman numerals survive the caps repair, so `Henry VIII` does
not become `Henry Viii`. The transform is idempotent -- rescanning a library
does not drift its names further.

*Titles.* Series annotations are lifted into proper series fields, both trailing
(`Castle Roogna (Xanth #3)`) and leading (`Xanth 03 - Castle Roogna`). The
author's own name is removed when it was folded into the title, in both
`<Title> by <Author>` and `<Author> - <Title>` forms -- but only when the
candidate phrase really is that author (two words or more, and 75% token
overlap), so a title that legitimately contains a person's name survives intact.
Release furniture (`(v5.0)`, `(retail)`, `(epub)`) is stripped *after* series
parsing, never before, or the series index leaves with the version marker. A
title that turns out to be nothing but furniture is left as it was rather than
emptied.

Together these handle a title field carrying four separate facts:

```
Isaac Asimov - R Daneel Olivaw 03 - The Robots of Dawn (v5.0).epub
```

which yields author `Isaac Asimov`, series `R Daneel Olivaw` #3, and title `The
Robots of Dawn`.

When a file's own metadata names no author at all, one is derived from an
`<Author>/<Title>/book.epub` library layout instead of being left blank -- the
folder names the author more reliably than parsing a filename does. This is a
fallback and only a fallback; see
[What gopds reads, and in what order](#what-gopds-reads-and-in-what-order).

When an EPUB lists several creators, the first author is used, not illustrators
or translators. Anything normalization cannot decide with certainty -- multi-author
strings, `writing as` pseudonyms, series text embedded in the author field -- is
flagged for review rather than rewritten on a guess.

**Background enrichment** (`POST /api/admin/enrich`) fills gaps from Open
Library and Google Books. It is deliberately conservative:

- **Dry run by default.** Pass `?apply=true` to write anything. Inspect the
  result with `GET /api/admin/enrich/proposals` first.
- **Gaps only.** A field that already has a local value is never overwritten;
  the EPUB is treated as more authoritative than a remote guess.
- **Only exact matches auto-apply.** A match needs an agreeing ISBN or a very
  strong title *and* author agreement. Weaker matches are queued for review.
- **Database only.** The enrichment pass itself does not modify EPUB files; it
  records proposals and, with `?apply=true`, the description. Writing the other
  fields into the files is a separate, explicit step --
  `POST /api/admin/enrich/apply`.
- **Locked books are skipped**, so manual edits are never clobbered.
- Rate-limited to one book per second (`ENRICH_RATE_MS` to adjust).
- **Open Library is asked first, and the chain stops on an exact match.** The
  lookups run in order -- Open Library by ISBN, Open Library search, Google
  Books by ISBN, Google Books search -- and an exact match ends the chain, since
  no later source can beat `exact`. Google Books is last on purpose: it enforces
  a hard daily quota and Open Library publishes none, so the limited budget is
  spent only when the free one came up short.
- **A refusal is not an absence.** A rate limit, timeout, dropped connection or
  upstream 5xx is treated as inconclusive: counted in `rate_limited` or
  `upstream_errors` rather than `no_match`, and **not** stamped as attempted, so
  the next sweep retries the book instead of writing it off on the strength of an
  error. Only an upstream that answered and genuinely had nothing is recorded as
  a miss. Individual lookups time out after 15 s (`ENRICH_HTTP_TIMEOUT_MS`).
- **Backs off when Google Books runs out of quota.** After a quota response,
  Google Books is skipped until the quota resets (midnight Pacific for the daily
  limit) and lookups continue with Open Library alone. The search and enrichment
  status responses carry a `notice` while this is in effect.

**Proposals are stored, not just reported.** Every suggestion an enrichment run
produces is written to an `enrich_proposals` table keyed by (book, field), so it
outlives the run and the process:

- `GET /api/books/{id}/proposals` — one book's pending suggestions, returned
  alongside what the file currently says, so the gap is visible without a
  second lookup. `?include_applied=true` includes ones already written.
- `GET /api/admin/proposals` — everything outstanding library-wide, with
  `?field=` and `?confidence=` filters and `?limit=`/`?offset=` paging, plus a
  `pending_by_field` summary.
- `POST /api/admin/enrich/apply` — writes stored proposals into the EPUB files.
  Name them explicitly, or filter in bulk:

  ```bash
  # one book, every pending field
  curl -X POST .../api/admin/enrich/apply -d '{"apply":[{"book_id":82}]}'

  # one book, chosen fields only
  curl -X POST .../api/admin/enrich/apply \
    -d '{"apply":[{"book_id":82,"fields":["subjects","description"]}]}'

  # bulk: the next 100 exact-confidence subject proposals, previewed
  curl -X POST .../api/admin/enrich/apply \
    -d '{"field":"subjects","confidence":"exact","limit":100,"dry_run":true}'
  ```

  It fills gaps only -- a field with a local value is reported as
  `skipped: already set` rather than overwritten -- and applied proposals are
  stamped so they leave the pending list. `"dry_run": true` reports what it
  would write and consumes nothing.

**Sweeps terminate.** Each lookup stamps `book_enrichment.attempted_at`
whatever the outcome, and the work queue takes `?offset=` as well as `?limit=`.
Without those, a book that cannot be improved sits at the head of a
`quality ASC` queue permanently and is re-queried on every pass, spending
upstream quota on a known failure. `?retry_after_hours=` sets how long an
attempt suppresses a retry (default one week; `0` disables skipping for a
deliberate re-sweep).

**Cover selection** picks the best artwork an EPUB actually contains, judged on
shape and resolution rather than filename order. Book covers are portrait and
roughly 2:3, so landscape and square images are rejected outright -- this is what
stops a large publisher logo from being chosen over the real cover. A sibling
`cover.jpg` next to the EPUB is used only when it beats the embedded artwork,
since those files are often one shared image copied across an author's whole
directory tree.

**Cover upgrade** (`POST /api/admin/covers/upgrade`) looks for better artwork
online for books whose covers are missing or below bookstore quality. It is
dry-run by default like enrichment, only replaces a cover when the replacement
is clearly better, and writes to the cover cache rather than to EPUB files.

`GET /api/admin/quality` reports library-wide health; `GET /api/admin/quality/queue`
returns the worst-scoring books first (`?limit=`, `?offset=`). The **Metadata
Review** button in the web UI (admin only) presents the same queue with per-book
Edit, Cover, Resolve and Lock actions, plus the enrichment and cover-upgrade
controls.

## Writing Metadata

Two endpoints write a book's metadata into its EPUB.

`PATCH /api/books/{id}/metadata` changes only the fields present in the body.
Everything absent is read back from the file and preserved:

```bash
curl -X PATCH .../api/books/82/metadata \
  -d '{"subjects":["Science Fiction","Adventure"]}'
```

`PUT` and `PATCH /api/books/{id}/metadata` obey one rule: **what you send is
what may change.**

| what the body does with a field | what happens to it |
| --- | --- |
| omits it | left exactly as it is |
| sends text | that value is written |
| sends `""` | the element is removed (except `title`, which is refused) |
| sends a list (`subjects`, `authors`, `identifiers`) | that list replaces the whole set, and may be shorter |

`authors` is how you add, rename or drop a co-author: it is the authoritative
contributor list. Sending the single `author` field instead rewrites the
primary `dc:creator` and leaves every other one alone, which is why dropping a
co-author needs the list. An empty `authors` list is refused rather than
obeyed -- a book with no author at all is not a state worth reaching.

```bash
# changes the series; every other field is untouched
curl -X PUT .../api/books/82/metadata -d '{"series":"Pern","series_index":"1"}'

# prunes three subjects down to one
curl -X PUT .../api/books/82/metadata -d '{"subjects":["Science Fiction"]}'

# removes the publisher, deliberately
curl -X PATCH .../api/books/82/metadata -d '{"publisher":""}'
```

That rule used not to exist. Absent and empty decoded identically, so a caller
sending only a title and author wiped `dc:description`, `dc:language`,
`dc:date` and `dc:publisher` with a `200 OK`. Omission cannot destroy anything
now, on either verb or in the writer underneath them -- an empty field is read
as "the caller had nothing to say about this", never as "delete it".

A field you **did** send is the only thing that can lose elements, and only
down to the number of values you sent. Everything else is held to a strict
no-loss rule by the write guard: a rewrite that would drop an element, strip an
`opf:` attribute or collapse two values into one on a field you never mentioned
is refused outright and the file is left untouched. Clearing `publisher` does
not license losing a `dc:date` in the same write.

`PATCH` is still the better choice when you hold only part of a record: it
reads the rest back from the file and reports what changed.

### Repeated fields

An EPUB may carry several `dc:creator` elements (co-authors, illustrators,
translators) and several `dc:identifier` elements (a publisher ISBN beside the
reader's UUID). The single-valued `author` and `identifier` fields address the
**primary** element only and leave the rest alone, so editing a co-authored
book no longer drops its second author.

To set the whole list, send `authors` or `identifiers` instead:

```bash
curl -X PATCH .../api/books/82/metadata \
  -d '{"authors":["Larry Niven","Steven Barnes"]}'
```

The primary element keeps its attributes (`opf:role`, `opf:file-as`, `id`)
across either form. `GET /api/books/{id}/metadata/live` and the write responses
return `authors` and `identifiers` as arrays, so a read-modify-write round trip
cannot silently flatten them.

### Refusing a damaging write

Every EPUB rewrite is compared against the file it is about to replace, and the
swap is abandoned if the new copy is **worse** than the original. The original
is left untouched and the call returns an error naming what would have been
lost:

```
refusing to write book.epub: package unique-identifier "uuid_id" no longer
resolves to a dc:identifier
```

What counts as worse:

- `</metadata>` disappeared, i.e. the OPF was truncated.
- `<package unique-identifier="X">` no longer resolves to a `<dc:identifier
  id="X">`. That reference dangling makes the OPF structurally invalid.
- A `<meta refines="#id">` that previously resolved no longer does -- the usual
  casualty is an EPUB3 subtitle carried as a second `dc:title`.
- `dc:title`, `dc:creator` or `dc:identifier` lost an element.
- One of those elements lost its attributes: `opf:scheme`, `opf:role`,
  `opf:file-as` or `id`. Stripping `opf:scheme` is what turns a distinguishable
  ISBN, ASIN and UUID into three anonymous strings.

The contract is deliberately **"no worse than before"** rather than "valid".
Real libraries are full of books that arrive already broken -- a
`unique-identifier` pointing at an id that never existed, a `refines` with no
target -- and refusing to write those would make them permanently uneditable.
Pre-existing faults are carried forward untouched; only new ones are blocked.

This exists because a writer bug of this kind is silent by construction: the
rewrite succeeds, the archive is valid, and nothing complains until something
tries to follow one of those references. A release of this server stripped
`opf:scheme` and `dc:title` ids from 446 books in a real library before anyone
noticed, and repairing them took a backup and a day. The check costs one extra
OPF parse per write.

It guards the cover-writing path as well, and an unreadable rewrite is refused
outright rather than allowed to replace a readable file.

### Previewing and verifying

Every write accepts `"dry_run": true`, which resolves the change, reports it and
touches nothing -- the file is left byte-identical.

Every write response says what moved, so verifying an edit is reading a field
rather than re-parsing the file:

```json
{
  "book_id": 82,
  "dry_run": false,
  "changed": {
    "subjects": { "from": [], "to": ["Science Fiction", "Adventure"] },
    "category": { "from": "/", "to": "Science Fiction/Adventure" }
  },
  "applied_fields": ["subjects"],
  "unchanged_fields": ["title", "authors", "language", "identifier"],
  "bytes": { "from": 2501372, "to": 2516176 },
  "metadata": { "...": "the file's state after the write" }
}
```

`PUT /api/books/{id}/cover` reports the same way, with a `cover_size` change
and a `would_write` list naming its targets under `dry_run`.

### Permissions

EPUB rewrites go to a temp file in the same directory and are renamed into
place, so a failed write leaves the original untouched. The replacement
inherits the original's permission bits; without that, a bulk run would leave
every touched file at the temp file's `0600` and lock out every reader but the
server. Ownership cannot be restored without privileges the server does not
have, so the rewritten file is owned by the server's uid -- mount the library
writable by that uid, and prefer group- or world-readable modes if other
services read the same files.

### After a metadata write

A metadata write refreshes the book's stored mod time, which means a plain
incremental rescan will consider the file unchanged and skip it. Category and
quality are recalculated by the write itself, but to re-derive them across the
library -- after a bulk run, say -- use `POST /api/admin/rescan?force=true`,
which re-reads and rescores everything without discarding the cover cache the
way a rebuild does.

## Upstream Rate Limits

Every upstream here -- Wikidata, Open Library, Google Books, Wikipedia and the
cover art hosts -- can refuse us for rate reasons, and the response is the same
each time: stop sending, wait at least as long as they asked, and say so.

This is not cosmetic. A swallowed 429 is indistinguishable from "this book is
not in the upstream catalogue", so a library-wide pass during a quota blip
silently writes off however much of the library the limit covered.

**What happens on a 429**

- The source is paused and **no further request is sent** until the pause
  expires. Services that ban clients for ignoring a 429 are not argued with.
- A `Retry-After` header always wins. Wikidata's query service answers without
  one, so its body (`"Please retry in 120 seconds"`) is parsed as well. Google
  Books' daily quota resumes at midnight Pacific rather than after an interval.
- Without any hint, the wait **escalates per consecutive strike**: 2, 4, 8, 16
  then 30 minutes. Strikes decay after an hour of good behaviour, so yesterday's
  throttling does not penalise today's first lookup.

**How you find out**

- Any endpoint whose lookup was refused answers **429 with `Retry-After` and
  `X-RateLimit-Source`**, rather than an empty result that reads as "nothing
  found".
- `GET /api/admin/rate-limits` lists every paused source with its resume time.
- The enrichment status, cover upgrade, metadata search and online cover
  responses all carry `notice` and `rate_limits`.
- The web UI shows a sticky banner naming each limited source with a live
  countdown, and disables the Wikidata series buttons while Wikidata is paused.

**What it means for a sweep**

- Enrichment counts rate-limited books in their own `rate_limited` field, kept
  separate from `no_match`.
- A rate-limited book is **not** stamped as attempted, so the next sweep retries
  it rather than excluding it from the retry window for a week.
- When every metadata source is paused the run stops and says so, instead of
  marching through the rest of the library to no purpose.

## Automation

`GET /api/admin/capabilities` describes the admin surface in machine-readable
form: every endpoint with the targets it writes (`epub:metadata`, `epub:cover`,
`file:cover.jpg`, `cache:data/covers`, `db:books`, ...), whether it supports
`dry_run`, and whether it is safe to drive in bulk. It also reports the library
paths, the outstanding proposal counts by field, the configured
`CATEGORY_SOURCE` and `ENRICH_RATE_MS`, and any upstream currently rate
limiting us (`rate_limits`).

It exists because the most important distinctions here are not visible from the
route names. `POST /api/admin/covers/upgrade` writes the **cover cache** and
never the books; `PUT /api/books/{id}/cover` with `write_to_epub` is what puts
artwork inside an EPUB. `POST /api/admin/enrich` writes **proposals** and never
the books; `POST /api/admin/enrich/apply` is what writes them in.

A bulk metadata pass therefore looks like:

```bash
# 1. discover what writes where
curl -b cookies .../api/admin/capabilities

# 2. gather proposals, paging and not re-trying recent failures
curl -b cookies -X POST '.../api/admin/enrich?limit=500&offset=0'

# 3. inspect before writing
curl -b cookies '.../api/admin/proposals?confidence=exact&limit=50'

# 4. preview, then write
curl -b cookies -X POST .../api/admin/enrich/apply \
  -d '{"confidence":"exact","limit":200,"dry_run":true}'
curl -b cookies -X POST .../api/admin/enrich/apply \
  -d '{"confidence":"exact","limit":200}'

# 5. re-derive categories and scores across the library
curl -b cookies -X POST '.../api/admin/rescan?force=true'
```

Admin endpoints need a session: `POST /api/auth/login` with a JSON
`{"username","password"}` body returns an `HttpOnly` cookie good for 12 hours.
Basic auth is not accepted.

### Keeping in step with an external importer

GoPDS discovers books by scanning `BOOK_PATH`; nothing hands books to it. If
something else owns that directory -- Readarr, Chaptarr, Calibre, a sync job --
then it moves, renames and deletes files underneath a catalogue that has already
indexed them, and GoPDS only notices on its next scan. An incremental scan keys
on modification time, so a file that moved without changing can stay stale.

`POST /api/admin/index` re-reads named books instead of the whole library:

```bash
curl -b cookies -X POST .../api/admin/index \
  -d '{"paths":["Larry Niven/Ringworld/Ringworld.epub"]}'
```

It **forces** by default, because the usual reason to name a path is that it
moved, and a rename leaves the modification time untouched. At most 500 paths
per call. The response reports each path as `indexed`, `unchanged`, `relinked`,
`removed`, `not_found` or `error`.

Three behaviours are worth knowing:

- **Paths from another application resolve automatically.** An importer reports
  `/ebooks/Author/Title/book.epub` where this server sees
  `/app/books/Author/Title/book.epub`. Rather than making you configure the
  mapping, the trailing components are matched against the library
  longest-first. Nothing outside `BOOK_PATH` can be reached.
- **A path whose file is gone removes its row.** A path that simply fails to
  resolve returns `not_found` and changes nothing -- an unrecognised path is
  never read as a deletion.
- **A rename keeps the book's id.** Report the old and new paths together and
  the existing row is repointed rather than replaced. This matters: review
  state, locks and download links all key off the book id. Note a plain
  library scan does *not* manage this -- it relinks by relative path, which a
  rename changes -- so a renaming importer is exactly the case worth wiring up.

### Webhook from an importer

`POST /api/admin/webhook/importer` accepts a **Webhook** connection directly, so
no glue script is needed. Set `WEBHOOK_TOKEN` and pass it as `X-Webhook-Token`
or `?token=`; while that variable is unset the endpoint refuses everything,
since an unauthenticated endpoint that mutates the catalogue is not something to
leave open. It is token-authenticated rather than session-based because a
webhook cannot log in.

Enable it on the events that move files -- on-import, on-upgrade, on-rename,
on-file-delete -- and it will index what the payload names. The importer's
**Test** button succeeds, so the connection can be saved, and events that carry
no file paths (author added, health issues) are accepted quietly rather than
reported as failures.

**Imports are curated.** An import or upgrade event does more than index: the
new book is queued, and a background worker looks it up upstream and improves
the EPUB in place. Setting the token on both ends is taken as consent to that;
`WEBHOOK_CURATE=off` turns it off. The response lists the queued ids in
`curation_queued` and returns at once -- curation can take tens of seconds per
book and runs one book at a time, paced like the bulk pass. The writes are the
conservative ones the bulk tools make:

- **Metadata gaps only, from an exact match only.** Empty fields (description,
  subjects, publisher, date, language, identifier) are filled; a value the file
  already has is never replaced. Weaker matches are stored as proposals and the
  book is flagged for review.
- **Same edition, same language.** An exact title-and-author match can be a
  translation. Unless an ISBN agrees, a match whose language differs from the
  book's -- or that declares none, when the book does -- is held for review
  rather than writing, say, an English blurb into a German book.
- **Covers only when flagged, and only by ISBN.** A cover the scan marked as
  missing, thin or broken is replaced when an ISBN lookup finds one clearly
  better. A title search can return another edition's art, so it is not trusted
  unattended. The new cover goes into the EPUB, a `cover.jpg` beside it, and the
  thumbnail cache.
- **Locked books are never touched**, and every EPUB write passes the
  [damaging-write check](#refusing-a-damaging-write).
- **Renames, retags and deletes only index.** Curating a retag would answer the
  importer rewriting a file by rewriting it again.

Each book gets one log line saying what happened, e.g.
`[curate] 56428 "Peculiar Stars": match exact via openlibrary; wrote description,subjects; cover unchanged (not flagged)`,
so `docker logs gopds | grep -F '[curate]'` is the audit trail.

The token may travel as `?token=`, since an importer's Webhook connection
cannot set headers; it is stripped from the URL before the request is logged.

Paths are extracted from anywhere in the payload rather than from one fixed
schema, since the `*arr` family disagrees about where they live
(`bookFiles[].path`, `renamedBookFiles[].previousPath`, `deletedFiles[].path`)
and the shape differs per event and per fork. Both `path` and `previousPath` are
taken, which is what lets a rename be recognised as one.

Both endpoints answer **409** with `Retry-After` while a library scan is
running. The two contend for SQLite's single writer -- a targeted index arriving
mid-scan was measured waiting 7 seconds against a 5 second busy timeout -- so
the collision is refused rather than gambled on. A webhook will fire again on
the next event; a script should retry.

What a connection on the importer **cannot** do is vet what GoPDS serves.
GoPDS reads the directory directly, so a validating webhook is a reporting
tool, not a gate; to gate, the importer has to stage files outside `BOOK_PATH`
and promote them only once they pass. It also cannot see GoPDS's own writes --
that is what [Refusing a damaging write](#refusing-a-damaging-write) is for.
And a validator is better off asking GoPDS about a book than reimplementing
EPUB parsing: `GET /api/books/{id}/metadata/live` and the quality score already
exist, and a second parser will drift from the one that matters.

## Email Book (Send to Kindle)

With SMTP configured, each book card gets an **Email Book** button that sends
the EPUB to a Kindle's Send to Kindle address (`name@kindle.com`). Amazon
converts EPUBs sent this way and delivers them to the reader's devices.

Setup:

1. Set all of `SMTP_SERVER`, `SMTP_PORT`, `SMTP_USER` and `SMTP_PASS` (and
   `SMTP_FROM` if the login is not an email address). Until all four are set the
   button is not shown; if `SMTP_SERVER`, `SMTP_USER` or `SMTP_PASS` is set
   without the others, the startup log names the missing ones.
2. Each reader adds the sender address to **Amazon > Manage Your Content and
   Devices > Preferences > Personal Document Settings > Approved Personal Document
   E-mail List**. Amazon silently discards mail from any other sender. The Email
   Book dialog shows which address to approve.

Each book is repaired for Send to Kindle on the way out, following
[kindle-epub-fix](https://github.com/innocenat/kindle-epub-fix). The library file
itself is never changed:

- pages without an encoding declaration get a UTF-8 one (Amazon otherwise
  assumes ISO-8859-1 and garbles accented characters);
- links to a page's `<body>` id are pointed at the page itself;
- image tags with no source are removed;
- a missing or undetermined (`und`) language becomes `en`, since Kindle refuses
  books without one, and free-text values like `US English (en-us)` are reduced
  to their language code. Languages Kindle does not support are left alone and
  reported back.

The attachment is sent as `application/epub+zip` under a plain-ASCII form of
the download name (`Piers_Anthony_-_Castle_Roogna.epub`), since accented
filenames are a known cause of rejection. Send to Kindle accepts
at most 50 MB per email, so larger books are refused with a message; your SMTP
provider may have a lower message limit (base64 adds about a third).

## UI Notes

- Browser UI is at `/`.
- `Group series` collapses each multi-book series into one stacked card; click it to
  expand the volumes.
- Admin login is required to see and use:
  - `Edit Metadata`, which also holds the series tools: `Find Series Books` (tag a
    series from Wikidata) and `Clean Up Series` (fix titles, authors and numbering
    for a whole series)
  - `Change Cover`
  - `Metadata Review` (quality queue, enrichment and cover upgrade)
  - `Rescan/Rebuild` controls
- OPDS clients can use `/opds` (or root with OPDS accept headers).

## Build and Run Locally

```bash
go build -o gopds ./cmd/gopds
./gopds
```

Run the checks CI runs with `go vet ./... && go test ./...`.

Then open:

- Web UI: `http://localhost:8880/`
- OPDS: `http://localhost:8880/opds`

## Utilities

`nester.go` is a standalone helper that reorganizes a flat directory of EPUBs into
`Title/Title.epub` subfolders, using each book's own metadata to name them (handy for
libraries full of hash-named files):

```bash
go run nester.go "/path/to/Some Author"
```

It is not part of the server build. Delete any stale shared `cover.jpg` in the directory
before rescanning.

## CI/CD

GitHub Actions workflow:

- `.github/workflows/docker-build.yml`
- Runs on push to `main`, `v*` tags, published releases, PRs, and manual dispatch
- Runs `go vet ./...` and `go test ./...` first; the image is only built if both pass
- Publishes to GHCR only for `v*` tags and published releases, tagged:
  - `latest`
  - the tag name
  - the commit SHA
- Uploads a compressed Docker image tarball artifact for every run (kept 14 days)

## Security Recommendations

- Use a strong `ADMIN_PASSWORD`, supplied via environment or secrets rather than a
  committed file.
- Run behind an HTTPS reverse proxy for internet exposure. The session cookie is only
  marked `Secure` when the server itself terminates TLS.
- Note that `/api/books` and `/download/{id}` are unauthenticated: anyone who can reach
  the server can enumerate and download the library.
- Email Book is unauthenticated too, like downloads. It can only send to the
  `EMAIL_ALLOWED_DOMAINS` (Kindle addresses by default), is limited to 20 emails an
  hour per client address, and runs at most two sends at once. Behind a reverse
  proxy all visitors share the proxy's address, and therefore that limit.
- Outbound cover fetches are restricted to an allowlist of Open Library, Google Books,
  Wikipedia and Wikimedia hosts.
- Protect `main` with required signed commits.
- Keep GHCR package visibility intentional (public/private).

## License

This project is licensed under the MIT License. See `LICENSE`.
