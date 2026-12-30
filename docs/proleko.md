# Proleko?

The guild magazine's pages on the new site, and how its editor-in-chief adds
an issue in the editing screen.

## Pages

Members only: the pages are in the member tree (`content-members/`) and Caddy
serves them only to someone signed in with the `membership` realm role, as on
the old site. The PDFs are not: see below.

| Address | What | Template |
|---|---|---|
| `/fi/jasenille/proleko/` | front page: the newest issue, the eight before it, the years | `layouts/proleko-home.html` |
| `/fi/jasenille/proleko/arkisto/` | every issue since 1999, by year | `layouts/proleko-archive.html` |
| `/fi/jasenille/proleko/verkkojulkaisut/` | the 16 web articles of spring 2020 | `layouts/proleko-posts.html`, `proleko-post.html` |
| `/en/members/proleko/`, `/en/members/proleko/archive/` | the same in English; the articles are Finnish only | as above |

The design follows the editors' sketch (`nettisivuvisiota.pptx`): a navy
masthead with the name in serif capitals, the newest cover large, "Tuoretta
tuotantoa" as a grid, and the years down the side. Every cover opens the PDF.

The menus name the pages with `members: true`, so the public build shows
them as plain text and never prints a member address.

Every image is under the gate as well. Hugo publishes processed images at
`/images/…`, which the gate does not cover, so `partials/proleko-gated.html`
copies each cover and banner to `/fi/jasenille/proleko/kuvat/`. The
articles' own pictures are files in the section,
`verkkojulkaisut/kuvat/`.

The old addresses are redirected by Caddy: `/fi/palvelut/proleko/…` to
`/fi/jasenille/proleko/…` and `/en/services/proleko/…` to
`/en/members/proleko/…`. Inside the member tree, `archives/` and
`posts/1/`…`16/` are Hugo aliases of the new pages, so every old link
lands on its page after sign-in.

## Where things are kept

Each issue is a data file and a PDF:

- `site/data/proleko/<year>-<number>.yaml`: year, number, title, the PDF's
  path below `params.prolekoMedia`, and optionally `cover`, an image in
  assets.
- The PDF in Azure Blob Storage, where the old site kept the magazine:
  storage account `prodekostorage`, container `media`, folder
  `proleko/archives/`, served through the CDN at
  `https://static.prodeko.org/media/proleko/archives/`
  (`params.prolekoMedia` in `hugo.toml`). The old issues keep their old names
  there (`2026/Proleko_1_2026.pdf`), so old links still work. **Not in git**:
  the 102 old issues are 1.3 GB, 70 of them are over the build's 5 MB limit and
  one is over GitHub's 100 MB limit.
- The cover: for the old issues an image in
  `site/assets/images/proleko/kannet/`, which Hugo resizes. For a new issue,
  unless the editor chooses one, the JPEG of the PDF's first page that is
  stored beside the PDF with the same name.

The storage account is geo-redundant, so the PDFs are not only on one disk.

**The PDFs are public**, as they were on the old site: the container allows
anonymous reads, so anyone with an address can download the file without
signing in. Only the pages listing them are members only. Moving
static.prodeko.org somewhere that checks the sign-in is
Prodeko/infrastructure#43; when that happens, change `prolekoMedia`, the
`media_url` of the PDF field in `static/admin/config.yml` and
`DefaultProlekoBlobURL` in `proxy/internal/config/config.go`.

## Adding an issue

In **prodeko.org/admin**, collection **Proleko?**, "New Proleko?-lehti":
year, number, title, then the PDF. The PDF field (`static/admin/proleko-pdf.js`)
renders the first page as the cover with pdf.js and sends both to the
proxy's `POST /proleko/pdf` (`proxy/internal/proleko`), which writes them to
the storage folder with the Azure SDK as
`<year>/proleko-<year>-<number>-<random>.pdf` and `.jpg`.
The field stores that path. Saving and publishing then work like any other
change: a pull request, a preview, and the site rebuilds on publish.

Each upload gets a new file name, so a draft never replaces the PDF that the
published page links to. A replaced PDF, or the PDF of a draft that is thrown
away, stays in storage with nothing linking to it.

The editor-in-chief needs ordinary website editor rights (`EDITOR_ROLES`).
The upload is behind the same session and role check as the rest of the
editing screen.

## Deployment checklist

1. **Azure**: the proxy signs in to `prodekostorage` with its shared key, from
   `PROLEKO_BLOB_KEY`, or without one with the host's managed identity. On
   prodeko-vm2, give the identity the Storage Blob Data Contributor role on
   the `media` container. The cluster gives apps no managed identity, so there
   the key is required.
2. **Proxy**: it uploads to `prodekostorage/media/proleko/archives/` by default
   (`config.DefaultProlekoBlobURL`); `PROLEKO_BLOB_URL` changes that.
3. **Caddy**: the playbook run in Prodeko/infrastructure#43 redirects the old
   addresses into `/fi/jasenille/proleko/` and `/en/members/proleko/` and
   points proleko.prodeko.org at the new pages.
4. **Keycloak**: give the editor-in-chief the website editor roles.

## Re-running the migration

`tools/proleko/old-archive.txt` is the old archive's list as it stood on
2026-11-25, saved from the logged-in page.
`python3 tools/import-proleko.py --post-images` rewrites the data files, each
naming its PDF by its old path on static.prodeko.org, and fetches any missing
cover or article picture. It does not touch the
hand-converted articles in `content-members/fi/jasenille/proleko/verkkojulkaisut/`.
