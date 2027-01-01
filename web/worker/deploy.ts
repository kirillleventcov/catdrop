/**
 * Puts the web app and the broker on a Cloudflare account: signs in, creates
 * the database and the secret the first time, and deploys. Run it again to
 * upgrade.
 *
 *   bun run deploy [--domain=drop.example.org]
 */
import { $ } from "bun";
import { existsSync, rmSync } from "node:fs";
import { join } from "node:path";

const here = import.meta.dir;
const DATABASE = "catdrop";
/** wrangler.toml with this account's details, beside it so its paths hold. */
const config = join(here, "wrangler.deploy.toml");
const wrangler = join(here, "node_modules/.bin/wrangler");

function die(message: string): never {
  console.error(`error: ${message}`);
  process.exit(1);
}

let domain = "";
for (const arg of process.argv.slice(2)) {
  if (!arg.startsWith("--domain=")) die(`unknown option ${arg}; usage: bun run deploy [--domain=drop.example.org]`);
  domain = arg.slice("--domain=".length).toLowerCase();
  if (!/^[a-z0-9-]+(\.[a-z0-9-]+)+$/.test(domain)) die(`"${domain}" is not a domain name`);
}
for (const f of ["main.js", "main.wasm.gz", "wasm_exec.js"]) {
  if (!existsSync(join(here, "../public", f))) die(`web/public/${f} is missing; run 'make web' first`);
}

$.cwd(here);
// However this ends: die() leaves without running a finally.
process.on("exit", () => rmSync(config, { force: true }));
process.on("uncaughtException", (e) => {
  die(e instanceof $.ShellError ? `${e.stdout}${e.stderr}`.trim() || e.message : String(e));
});

// whoami exits 0 either way, so go by what it says.
if (!process.env.CLOUDFLARE_API_TOKEN && !(await $`${wrangler} whoami`.nothrow().text()).includes("logged in")) {
  await $`${wrangler} login`;
}

async function databaseId(): Promise<string | undefined> {
  const list = JSON.parse(await $`${wrangler} d1 list --json`.text()) as { name: string; uuid: string }[];
  return list.find((d) => d.name === DATABASE)?.uuid;
}
let id = await databaseId();
if (!id) {
  console.log("==> Creating the database");
  await $`${wrangler} d1 create ${DATABASE}`.quiet();
  id = (await databaseId()) ?? die("the database was created but is not listed; run this again");
}

let toml = (await Bun.file(join(here, "wrangler.toml")).text()).replace("REPLACE_WITH_YOUR_DATABASE_ID", id);
if (domain) toml = `routes = [{ pattern = "${domain}", custom_domain = true }]\n${toml}`;
await Bun.write(config, toml);
console.log("==> Preparing the database");
await $`${wrangler} d1 execute ${DATABASE} --remote --yes --config ${config} --file ../../worker/schema.sql`.quiet();

console.log("==> Deploying");
const out = await $`${wrangler} deploy --config ${config}`.text();
console.log(out);

// The broker refuses to store anything until this is set. It is made once
// and never shown: nobody needs to know it.
const secrets = JSON.parse(await $`${wrangler} secret list --config ${config}`.text()) as { name: string }[];
if (!secrets.some((s) => s.name === "RATE_LIMIT_SALT")) {
  const salt = Buffer.from(crypto.getRandomValues(new Uint8Array(32))).toString("hex");
  await $`${wrangler} secret put RATE_LIMIT_SALT --config ${config} < ${new Response(salt)}`.quiet();
}

const origin = domain ? `https://${domain}` : out.match(/https:\/\/\S+\.workers\.dev/)?.[0];
console.log(`
Short links and the web app are up at ${origin ?? "the address above"}.

On your own computer, tell catdrop to use them, once:

    catdrop config set broker ${origin ?? "https://<that address>"}

You still need a relay: 'catdrop config set relay <host>', or a registry.`);
