# website/ — the retired docs host

The orun docs live at **https://orun.dev/docs/**, the site that also serves
the landing page and the installer. Nothing in this directory builds them.

What is left here is the old host, `orun-docs.pages.dev` (the `orun-docs`
Cloudflare Pages project), turned into a redirect so that every link to it —
in search results, old READMEs, issues — keeps working:
`functions/_middleware.js` 301s every path to the same page under
`https://orun.dev/docs/`, query string included (`/cli/orun` →
`/docs/cli/orun/`). A section folder with no page of its own (`/cli/`) goes to
the section's first page. `old-pages.txt` lists the pages the old site had, so
the check covers each of them. `public/` holds a one-line page the middleware never lets
anyone see; Pages needs a directory to deploy.

It is published by `.github/workflows/docs-redirect.yml`: a push to `main`
that changes this directory deploys it and then checks the live host, and
**Run workflow** in the Actions tab does the same by hand. The workflow uses
the repository's `CLOUDFLARE_ACCOUNT_ID` and `CLOUDFLARE_API_TOKEN` secrets,
which must belong to the account that holds the project, with Pages edit
access.

Check the redirects without publishing:

```bash
node website/check.mjs                              # the function
node website/check.mjs https://orun-docs.pages.dev  # the live host
```

To publish from a machine instead:

```bash
cd website
wrangler login
wrangler pages deploy public --project-name orun-docs --branch main
```

`wrangler` uploads `functions/` from the directory it runs in, so run it here.
