// orun-docs.pages.dev is retired. The orun docs moved to
// https://orun.dev/docs/ (sourceplane/orun-website), and this Pages project now
// only redirects: every path, with its query string, 301s to the same page
// there. Pre-move URLs had no /docs prefix (orun-docs.pages.dev/cli/orun/ ->
// orun.dev/docs/cli/orun/); a path that already starts with /docs keeps it.
// Pages on orun.dev end in a slash, so the slash is added here: one redirect,
// not two. Release notes have dots in their names (/release-notes/v2.9.0), so
// only known file types count as files.
const FILE = /\.(?:css|gif|html|ico|jpe?g|js|json|map|png|svg|txt|webp|woff2?|xml)$/i;

export async function onRequest({ request }) {
  const url = new URL(request.url);
  let path = url.pathname === '/docs' || url.pathname.startsWith('/docs/') ? url.pathname : `/docs${url.pathname}`;
  if (!path.endsWith('/') && !FILE.test(path)) path += '/';
  return Response.redirect(`https://orun.dev${path}${url.search}`, 301);
}
