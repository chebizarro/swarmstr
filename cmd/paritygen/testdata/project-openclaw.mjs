// Independent baseline evidence, not used by paritygen.
// Run with Node 26: node project-openclaw.mjs /path/to/pinned/openclaw
import { existsSync } from "node:fs";
import { registerHooks } from "node:module";
import { resolve } from "node:path";
import { pathToFileURL } from "node:url";

if (!process.argv[2]) throw new Error("expected path to pinned OpenClaw checkout");
const root = pathToFileURL(resolve(process.argv[2]) + "/");
registerHooks({
  resolve(specifier, context, next) {
    if (specifier.startsWith(".") && specifier.endsWith(".js") && context.parentURL) {
      const source = new URL(specifier.slice(0, -3) + ".ts", context.parentURL);
      if (existsSync(source)) return next(source.href, context);
    }
    return next(specifier, context);
  },
});
process.env.OPENCLAW_ENABLE_PRIVATE_QA_CLI = "1";
const core = await import(new URL("src/cli/program/core-command-descriptors.ts", root));
const sub = await import(new URL("src/cli/program/subcli-command-metadata.ts", root));
console.log(JSON.stringify({
  core: core.getCoreCliCommandNamesCore(),
  subcli: sub.getSubCliCommandMetadata().map(entry => entry.name),
}, null, 2));
