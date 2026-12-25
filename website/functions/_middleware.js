// orun-docs.pages.dev is retired. The orun docs moved to
// https://orun.dev/docs/ (sourceplane/orun-website), and this Pages project now
// only redirects: every path, with its query string, 301s to the same page
// there. Pre-move URLs had no /docs prefix (orun-docs.pages.dev/cli/orun/ ->
// orun.dev/docs/cli/orun/); a path that already starts with /docs keeps it.

// The old site had section folders with no page of their own (/cli/, /start/),
// and orun.dev has none either. Someone who shortens an old link gets the
// section's first page instead of a 404.
const SECTIONS = {
  '/docs/ai-context/': '/docs/ai-context/orun-repositories/',
  '/docs/architecture/': '/docs/architecture/internals/',
  '/docs/cli/': '/docs/cli/orun/',
  '/docs/cockpit/': '/docs/cli/orun-tui/',
  '/docs/compositions/': '/docs/concepts/compositions/',
  '/docs/concepts/': '/docs/concepts/intent-model/',
  '/docs/examples/': '/docs/examples/review-pull-request/',
  '/docs/execute/': '/docs/execute/runners/',
  '/docs/overview/': '/docs/overview/what-is-orun/',
  '/docs/reference/': '/docs/reference/configuration/',
  '/docs/start/': '/docs/start/installation/',
};
// Pages on orun.dev end in a slash, so the slash is added here: one redirect,
// not two. Release notes have dots in their names (/release-notes/v2.9.0), so
// only known file types count as files.
const FILE = /\.(?:css|gif|html|ico|jpe?g|js|json|map|png|svg|txt|webp|woff2?|xml)$/i;

export async function onRequest({ request }) {
  const url = new URL(request.url);
  let path = url.pathname === '/docs' || url.pathname.startsWith('/docs/') ? url.pathname : `/docs${url.pathname}`;
  if (!path.endsWith('/') && !FILE.test(path)) path += '/';
  path = SECTIONS[path] ?? path;
  return Response.redirect(`https://orun.dev${path}${url.search}`, 301);
}
