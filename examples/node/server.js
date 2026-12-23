const http = require("node:http");

const server = http.createServer((req, res) => {
  if (req.url === "/health") return res.end("ok\n");
  res.end(`Hello from Node.js, release ${process.env.TCLOUD_RELEASE}\n`);
});
server.listen(process.env.PORT, () => console.log("listening on", process.env.PORT));
process.on("SIGTERM", () => server.close(() => process.exit(0)));
