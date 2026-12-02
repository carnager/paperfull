# paperfull

A document archive for your own machine. You throw scans, PDFs and office
files at it, it reads them, files them, and lets you find them again.

I liked the idea of paperless-ngx but not running Docker, Redis, Celery,
Postgres and a pile of Python workers to keep a few hundred letters in
order. paperfull is one Go binary and one SQLite file. It idles at around
20 MB of RAM.

## What it does

- Reads scans and photos with tesseract and stores a searchable PDF next to
  the original. PDFs that already have text are left alone. Pages that went
  through the scanner sideways or upside down get turned the right way.
- Guesses sender, type, tags and date for each new document. It learns from
  the documents you've already sorted, and you can add your own rules
  ("anything mentioning 'Stadtwerke' is from Stadtwerke").
- Optionally asks a local language model (Ollama) who sent a letter and what
  it is about. Useful for senders it hasn't seen before. Nothing leaves your
  machine.
- Search that finds words inside words: `rechnung` matches
  "Stromrechnung". Filters like `from:stadtwerke tag:steuer after:2023`.
- Keeps the files on disk in plain folders, `Sender/Year/Date Title.pdf`,
  renamed when you change something. You can browse your archive without
  paperfull running, and nothing is locked into a database.
- Watches a folder for new scans, and has a REST API for scripts.

New documents land in an inbox. You open one, fix whatever it got wrong,
press Done and get the next one. Every document you sort makes the guesses
for the next ones better.

## Getting started

1. **Install it.** On Arch Linux there's a package in the
   [mooned repository](https://repo.mooned.de); it pulls in everything
   paperfull needs:

   ```sh
   sudo pacman -S paperfull-git
   systemctl --user enable --now paperfull
   ```

   Elsewhere, see [Building it yourself](#building-it-yourself).

2. **Open http://localhost:8484.** paperfull asks a few questions: which
   languages your documents are in, how dates are written, which folder to
   watch for scans, whether your phone may connect too, and whether to use
   AI suggestions. It guesses the answers from your system, so usually you
   just press **Start using paperfull**.

3. **Add documents.** Drag them onto the page, or save scans into the
   watched folder (`~/Scans/inbox` unless you picked another one). They show
   up in the inbox a few seconds later. `samples/` has a scanned invoice, a
   Word letter and a password-protected bank statement (the password is
   `geheim`) to try it with.

If something is missing (a program, the text recognition data for a
language), paperfull says so at the top of every page, with the command
that installs it. Everything from the setup can be changed later under
**Settings**, without restarting.

On a server without a desktop, use the system service instead:
`sudo systemctl enable --now paperfull` keeps everything in
`/var/lib/paperfull` (watched folder: `/var/lib/paperfull/inbox`). Open
`http://localhost:8484` on that machine, or through an SSH tunnel
(`ssh -L 8484:localhost:8484 server`), to set it up.

### Other devices

Under Settings → *Who can open paperfull?* choose **Also other devices in
my network** and pick a password. paperfull then shows the addresses to
open on your phone. Until you do that, it only answers on the computer it
runs on, and other websites open in your browser can't reach it either.

### Building it yourself

You need Go 1.26 or newer, tesseract and poppler:

```sh
# Debian / Ubuntu
sudo apt install tesseract-ocr tesseract-ocr-eng tesseract-ocr-osd poppler-utils
# Fedora
sudo dnf install tesseract poppler-utils
# macOS
brew install tesseract tesseract-lang poppler

go build -o paperfull ./cmd/paperfull
./paperfull -data ~/.local/share/paperfull
```

Add the tesseract data for your language (`tesseract-ocr-deu` for German,
and so on); the setup page tells you the exact package if it's missing.
LibreOffice (exact previews of office files) and
[Ollama](https://ollama.com) (AI suggestions) are optional.
`packaging/arch/` has systemd units for running it in the background.

## Options for experts

You don't need any of these: everything people usually change is in
Settings. Options given on the command line or as environment variables
win over Settings, and Settings shows them as fixed. `paperfull -h` lists
all of them.

| Option | Variable | Default |
|---|---|---|
| `-data` | `PAPERFULL_DATA` | `./data` |
| `-port` | `PAPERFULL_PORT` | `8484` |
| `-listen` | `PAPERFULL_LISTEN` | from Settings (`127.0.0.1` or all addresses) |
| `-token` | `PAPERFULL_TOKEN` | the password from Settings |
| `-consume` | `PAPERFULL_CONSUME` | from Settings |
| `-lang` | `PAPERFULL_OCR_LANG` | from Settings |
| `-date-order` | `PAPERFULL_DATE_ORDER` | from Settings |
| `-ai`, `-ai-model` | `PAPERFULL_AI_URL`, `PAPERFULL_AI_MODEL` | from Settings |
| `-trash-days` | `PAPERFULL_TRASH_DAYS` | from Settings (30) |
| `-filename-format` | `PAPERFULL_FILENAME_FORMAT` | `{correspondent}/{year}/{created} {title}` |
| `-libreoffice` | `PAPERFULL_LIBREOFFICE` | `auto` |
| `-tool-timeout` | `PAPERFULL_TOOL_TIMEOUT` | `10m` per run of tesseract, pdftoppm, … |

The filename format understands `{correspondent}`, `{type}`, `{title}`,
`{created}`, `{year}`, `{month}`, `{day}`, `{id}`, `{tags}` and
`{original_name}`.

## File types

| Files | What happens |
|---|---|
| PDF | Uses the text if there is any, otherwise OCR and a searchable copy. In PDFs where only some pages are scans, just those pages are read |
| JPEG, PNG, TIFF (also multi-page), WebP, GIF, BMP | OCR, stored with a searchable PDF |
| .docx, .xlsx, .pptx, .odt, .ods, .odp | Text is read straight from the file. With LibreOffice installed you also get a PDF that looks like the original; without it, a simpler preview with headings, tables and images |
| .txt | Stored as it is |

Old `.doc`/`.xls` files and iPhone HEIC photos aren't supported yet.

LibreOffice is picked up automatically if it's installed, including the
macOS app. Use `-libreoffice off` to skip it.

## The watched folder

paperfull waits until a file stops changing, so a scanner that's still
writing doesn't get interrupted. Once a file is stored it's removed from the
folder. Files that can't be added (broken, unsupported, already in the
archive) go to `.failed/` with a short note explaining why.

Sub-folder names become tags. Scanning into `inbox/Steuer/` tags the
document "Steuer". Turn that off with `-consume-subdir-tags=false`.

The system service may only use folders inside `/var/lib/paperfull`. To
watch another folder, run `sudo systemctl edit paperfull` and add
`ReadWritePaths=/path/to/folder` under `[Service]`; Settings tells you
this if it happens.

## Password-protected PDFs

Bank statements and payslips often need a password to open. paperfull
notices, keeps the file aside and asks you for the password, either right
away in a dialog or later from the Activity page. Once unlocked, the
document is stored without the password, so you're never asked again.
PDFs that only block printing or editing are added without asking.

Locked files wait in `data/locked/` and survive restarts until you unlock
or discard them. If the document can't be added after unlocking, the locked
file stays there and you can try again.

## Uploads that fail

Uploaded files that can't be added (unsupported, broken, or OCR failed)
are kept in `data/failed/` with a `.err` note, like the watched folder's
`.failed/`. Activity shows where.

## Trash

Deleting a document moves it to the trash, with its files in
`data/trash/`. From there you can restore it or delete it for good. After
30 days (`-trash-days`) it's deleted automatically.

## Dates

The document's date is the one labelled as such ("Datum:", "Erstellt",
"Musterstadt, den …"), otherwise the first date in it, otherwise the month
it names ("für August 2023"). Dates of birth, due dates, periods, "Kunde
seit" and dates much older than the rest (an entry date on a payslip) are
skipped. The AI's date is checked the same way. A document without any
date in it gets the one in its file name (`2024-03-12 Rechnung.pdf`,
`scan_20240312.pdf`), else the day the scanner made the PDF (unless the
scanner's clock was reset), else the file's date.

## How sorting works

Each sender, type and tag has a setting for when it's assigned on its own:

- **Learn from my documents** (default). New documents get the labels of
  the most similar documents you've already sorted. Your own name and
  address are ignored, since they're on every letter.
- **Text contains any / all of these words**, **this exact phrase**, or a
  **regular expression**.
- **Never**, if you only want to set it by hand.

Rules always win. Learned guesses are only trusted when several similar
documents agree.

Ended up with doubles like "Rechnung" and "Rechnungen"? Open one under
Senders, Types or Tags and use *Merge into another type*: its documents
move over and it is removed.

## AI suggestions

If [Ollama](https://ollama.com) runs on your computer, the setup page finds
it and offers a model that suits your graphics card (`qwen3.6:35b-a3b`
with 12 GB or more, `qwen3:8b` with 6 GB, `qwen3:4b` otherwise). If the
model isn't there yet, paperfull downloads it when you save. Ollama on
another computer works too: enter its address under *Ollama on another
computer*.

It suggests sender, type, title and date. A sender you already have is
filled in directly, even if the letter spells it differently ("Stadtwerke
Musterstadt GmbH" and "Stadtwerke Musterstadt" are the same). A new sender
is only pre-filled and gets created when you press Done, so your list
doesn't fill up with junk. If it comes up with a type or sender you don't
have yet, paperfull asks it once more whether that's just another word for
one you have ("Gehaltsmitteilung" for "Gehaltsabrechnung", "Melteser" for
"Malteser"). The title comes from the AI too; the file name
is only used when there is no AI answer (a title you give when uploading
always wins).

With qwen3.6:35b-a3b on a 12 GB GPU this takes a second or two per document
once the model is loaded (loading takes about 10 seconds).
If Ollama isn't running or doesn't answer in time (busy with another
program, for example), documents are stored as usual and paperfull asks
again once it has nothing else to do. Only fields that still hold its own
guess are filled in; what you changed stays. Older documents have a
"Fill in with AI" button, which goes ahead of documents being imported.

## Search

| Query | Finds |
|---|---|
| `strom rechnung` | documents with both words, also inside longer words |
| `"exact phrase"` | that phrase |
| `gas OR strom` | either word |
| `-mahnung` | everything without that word |
| `title:vertrag` | only in titles |
| `tag:steuer`, `-tag:paid`, `tag:none` | by tag |
| `from:stadtwerke`, `from:none` | by sender |
| `type:invoice` | by type |
| `after:2023-05`, `before:2024`, `year:2022` | by document date |
| `inbox:yes` | not reviewed yet |

Names with spaces need quotes: `tag:"Steuer 2023"`. You rarely need to type
any of this; the filter buttons above the results do it for you.

## API

Send `Authorization: Bearer <password>` if you've set a password.

```sh
# upload, optionally with metadata (ids or names; new names are created)
curl -H "Authorization: Bearer $TOKEN" \
     -F document=@scan.pdf -F tags=Steuer,2024 -F correspondent=Finanzamt \
     http://127.0.0.1:8484/api/documents

# same, as raw body, waiting until it's processed
curl -H "Authorization: Bearer $TOKEN" --data-binary @scan.pdf \
     "http://127.0.0.1:8484/api/documents?filename=scan.pdf&wait=true"

# search
curl -H "Authorization: Bearer $TOKEN" \
     "http://127.0.0.1:8484/api/documents?q=from:stadtwerke+year:2025"
```

| Endpoint | |
|---|---|
| `GET /api/documents?q=&sort=&limit=&offset=` | search |
| `POST /api/documents` | upload, returns a task |
| `GET`, `PATCH`, `DELETE /api/documents/{id}` | read, change, move to the trash (`?permanent=true`: delete for good) |
| `POST /api/documents/{id}/restore` | bring back from the trash |
| `GET /api/documents?trash=true` | search the trash |
| `POST /api/trash/empty` | empty the trash |
| `POST /api/documents/bulk` | change several at once, or `"delete": true` (with `"permanent": true` for good) or `"restore": true` |
| `GET /api/documents/{id}/original`, `/archive`, `/thumb` | files |
| `POST /api/documents/{id}/reprocess` | read the document again |
| `POST /api/documents/{id}/ai` | ask the AI, without saving |
| `GET /api/tasks`, `/api/tasks/{id}` | processing status |
| `POST /api/tasks/{id}/unlock` | `{"password": "…"}` for a locked PDF |
| `DELETE /api/tasks/{id}` | discard a locked PDF |
| `GET /api/events` | live updates (server-sent events) |
| `GET`, `POST /api/tags`, `/api/correspondents`, `/api/document_types` | list, create |
| `GET`, `PATCH`, `DELETE /api/{kind}/{id}` | one tag, sender or type |
| `POST /api/{kind}/{id}/merge` | move its documents to `{"into": id}` and remove it |

`PATCH` takes `title`, `created` (YYYY-MM-DD), `notes`, `inbox`,
`correspondent` and `document_type` (id, name or `null`), and `tags`,
`add_tags`, `remove_tags`.

## Where your data is

```
data/
  paperfull.db      sorting, text and search index
  originals/        your files, as uploaded
  archive/          searchable PDFs paperfull made
  locked/           password-protected PDFs waiting for their password
  queue/            uploads that haven't been stored yet
  failed/           uploads that couldn't be added, with a note why
  trash/            files of deleted documents
  thumbs/
```

To back up, stop paperfull and copy the whole folder. While it runs, copy
everything except the database and take that with
`sqlite3 data/paperfull.db ".backup paperfull.db"`. If you ever only restore
the database, run `paperfull reindex` to rebuild the search index.

If paperfull stops halfway through something (a crash, a power cut, a
reboot), nothing is lost: files in the watched folder and uploads stay
until they're stored, and are picked up again on the next start. On every
start paperfull also compares the database with the files and repairs what
it can, for example a file that was renamed but not yet recorded. What it
can't repair is logged. `paperfull check` shows the same report without
changing anything.

## Things it doesn't do (yet)

- Multiple users. There's one login.
- Email import.

## Development

```sh
go test ./...
```

The tests don't need Ollama: they use a fake model server. Tests that
need tesseract, poppler or LibreOffice skip themselves when those aren't
installed.
