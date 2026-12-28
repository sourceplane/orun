const http = require('node:http');

const handler = (req, res) => {
  const found = req.url === '/healthz' || req.url === '/orders';
  res.statusCode = found ? 200 : 404;
  res.setHeader('content-type', 'application/json');
  res.end(JSON.stringify(req.url === '/orders' ? { orders: [] } : { ok: found }));
};

module.exports = { handler };
if (require.main === module) http.createServer(handler).listen(process.env.PORT);
