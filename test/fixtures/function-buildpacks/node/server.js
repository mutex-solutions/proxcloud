const http = require("node:http")
const ms = require("ms") // fails at start when the build did not install the dependency

const reply = "buildpacks-node v1\n"

http.createServer((_, res) => res.end(reply))
  .listen(process.env.PORT, "0.0.0.0", () => console.log(`started in ${ms(Math.round(process.uptime() * 1000))}`))
