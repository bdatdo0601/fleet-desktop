import { execFile } from "node:child_process";
import * as crypto from "node:crypto";
import * as fs from "node:fs/promises";
import * as path from "node:path";
import { promisify } from "node:util";

const execFileAsync = promisify(execFile);
const MAX_RUNTIME_BYTES = 128 * 1024 * 1024;

const TARGETS = [
  { goos: "darwin", goarch: "arm64" },
  { goos: "darwin", goarch: "amd64" },
  { goos: "linux", goarch: "arm64" },
  { goos: "linux", goarch: "amd64" },
];

const WORKER_TARGETS = [
  { goos: "linux", goarch: "arm64" },
  { goos: "linux", goarch: "amd64" },
];

function readFlag(args, name) {
  const idx = args.indexOf(name);
  if (idx === -1 || idx + 1 >= args.length) {
    return undefined;
  }
  return args[idx + 1];
}

async function copyDir(srcDir, dstDir) {
  await fs.mkdir(dstDir, { recursive: true });
  const entries = await fs.readdir(srcDir, { withFileTypes: true });
  for (const entry of entries) {
    const srcPath = path.join(srcDir, entry.name);
    const dstPath = path.join(dstDir, entry.name);
    if (entry.isDirectory()) {
      await copyDir(srcPath, dstPath);
    } else if (entry.isFile()) {
      await fs.copyFile(srcPath, dstPath);
    }
  }
}

async function sumDirBytes(dir) {
  const entries = await fs.readdir(dir, { withFileTypes: true });
  let total = 0;
  for (const entry of entries) {
    const full = path.join(dir, entry.name);
    if (entry.isDirectory()) {
      total += await sumDirBytes(full);
    } else if (entry.isFile()) {
      total += (await fs.stat(full)).size;
    }
  }
  return total;
}

async function runCmd(cmd, args, cwd, extraEnv) {
  await execFileAsync(cmd, args, {
    cwd,
    env: { ...process.env, ...extraEnv },
    maxBuffer: 32 * 1024 * 1024,
  });
}

async function buildWorkers(repoRoot, workersDir, sanitized) {
  await fs.mkdir(workersDir, { recursive: true });
  const outputs = [];
  for (const wt of WORKER_TARGETS) {
    const name = `desktop-worker-${wt.goos}-${wt.goarch}`;
    const outPath = path.join(workersDir, name);
    await runCmd(
      "go",
      ["build", "-trimpath", `-ldflags=-s -w -X main.Version=${sanitized}`, "-o", outPath, "./cmd/desktop-worker"],
      repoRoot,
      { CGO_ENABLED: "0", GOOS: wt.goos, GOARCH: wt.goarch },
    );
    await fs.chmod(outPath, 0o755);
    outputs.push({ name, path: outPath });
  }
  return outputs;
}

async function buildTarget({ goos, goarch, version, repoRoot, outRoot, workers, includeSuffix }) {
  const stageDir = path.join(outRoot, `stage-${goos}-${goarch}`);
  const runtimeDir = path.join(stageDir, "runtime");
  await fs.rm(stageDir, { recursive: true, force: true });
  await fs.mkdir(runtimeDir, { recursive: true });

  const sanitized = version.trim().replace(/\s+/g, "-");
  const binOut = path.join(runtimeDir, "fleet-desktop");
  await runCmd(
    "go",
    ["build", "-trimpath", `-ldflags=-s -w -X main.Version=${sanitized}`, "-o", binOut, "./cmd/fleet-desktop"],
    repoRoot,
    { CGO_ENABLED: "0", GOOS: goos, GOARCH: goarch },
  );
  await fs.chmod(binOut, 0o755);

  for (const w of workers) {
    const dst = path.join(runtimeDir, w.name);
    await fs.copyFile(w.path, dst);
    await fs.chmod(dst, 0o755);
  }

  const runtimeBytes = await sumDirBytes(runtimeDir);
  if (runtimeBytes > MAX_RUNTIME_BYTES) {
    throw new Error(`runtime/ size ${runtimeBytes} exceeds ${MAX_RUNTIME_BYTES}`);
  }

  const manifestRaw = await fs.readFile(path.join(repoRoot, "fleet-plugin", "manifest.json"), "utf8");
  const manifestObj = JSON.parse(manifestRaw);
  manifestObj.version = sanitized.replace(/^v/, "");
  await fs.writeFile(path.join(stageDir, "manifest.json"), `${JSON.stringify(manifestObj, null, 2)}\n`, "utf8");

  await copyDir(path.join(repoRoot, "fleet-plugin", "schemas"), path.join(stageDir, "schemas"));
  await copyDir(path.join(repoRoot, "fleet-plugin", "skills"), path.join(stageDir, "skills"));
  await copyDir(path.join(repoRoot, "vm"), path.join(stageDir, "vm"));

  const tarName = includeSuffix
    ? `fleet-desktop-plugin-${sanitized}-${goos}-${goarch}.tar.gz`
    : `fleet-desktop-plugin-${sanitized}.tar.gz`;
  const tarPath = path.join(outRoot, tarName);
  await runCmd("tar", ["-czf", tarPath, "-C", stageDir, "."], repoRoot);

  const tarBytes = await fs.readFile(tarPath);
  const sha256 = crypto.createHash("sha256").update(tarBytes).digest("hex");
  await fs.rm(stageDir, { recursive: true, force: true });

  return { tarName, tarPath, sha256, bytes: tarBytes.length, runtimeBytes, goos, goarch };
}

async function main() {
  const args = process.argv.slice(2);
  const version = readFlag(args, "--version") ?? "0.1.0";
  const sanitized = version.trim().replace(/\s+/g, "-");
  const allTargets = args.includes("--all-targets");
  const goos = readFlag(args, "--goos") ?? "darwin";
  const goarch = readFlag(args, "--goarch") ?? "arm64";
  const repoRoot = path.resolve(path.dirname(new URL(import.meta.url).pathname), "..");
  const outRoot = path.join(repoRoot, "dist-release");
  const workersDir = path.join(outRoot, "workers");

  await fs.rm(outRoot, { recursive: true, force: true });
  await fs.mkdir(outRoot, { recursive: true });

  const workers = await buildWorkers(repoRoot, workersDir, sanitized);
  const targets = allTargets ? TARGETS : [{ goos, goarch }];
  const results = [];
  for (const t of targets) {
    results.push(
      await buildTarget({
        goos: t.goos,
        goarch: t.goarch,
        version: sanitized,
        repoRoot,
        outRoot,
        workers,
        includeSuffix: allTargets,
      }),
    );
  }
  await fs.rm(workersDir, { recursive: true, force: true });

  const sums = results.map((r) => `${r.sha256}  ${r.tarName}`).join("\n");
  await fs.writeFile(path.join(outRoot, "SHA256SUMS"), `${sums}\n`, "utf8");
  console.info(JSON.stringify(allTargets ? { targets: results } : results[0], null, 2));
}

await main();
