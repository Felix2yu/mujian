import { existsSync, readdirSync, readFileSync, statSync, writeFileSync } from 'node:fs';
import { execSync } from 'node:child_process';
import { fileURLToPath } from 'node:url';
import { dirname, join, relative, sep } from 'node:path';

const here = dirname(fileURLToPath(import.meta.url));
const root = join(here, '..');
const distDir = join(root, 'dist');
const staticDir = join(root, 'static');

// 用 git sha 作为构建版本号（CI / 本地均可用）；取不到时退化为时间戳，保证每次构建字节不同
function resolveVersion() {
  let version = '';
  try {
    version = execSync('git rev-parse --short HEAD', { stdio: ['ignore', 'pipe', 'ignore'] })
      .toString()
      .trim();
  } catch {
    /* 非 git 环境 */
  }
  if (!version) version = 'dev-' + Date.now().toString(36);
  return version;
}

// 递归扫描构建产物，生成离线预缓存清单（URL 形式）。
// 排除 sw.js 自身、index.html（映射为导航入口 '/'）与系统噪声文件。
function collectPrecacheAssets(dir) {
  const urls = ['/'];
  const walk = (current) => {
    for (const name of readdirSync(current)) {
      if (name === '.DS_Store' || name === '.gitkeep') continue;
      const full = join(current, name);
      const stat = statSync(full);
      if (stat.isDirectory()) {
        walk(full);
        continue;
      }
      const rel = relative(dir, full).split(sep).join('/');
      if (rel === 'sw.js' || rel === 'index.html') continue;
      urls.push('/' + rel);
    }
  };
  walk(dir);
  return Array.from(new Set(urls)).sort();
}

export function generateServiceWorker() {
  if (!existsSync(join(distDir, 'index.html'))) {
    throw new Error(
      `[build-sw] 未找到 ${join(distDir, 'index.html')}：请先完成 vite build 再生成 service worker`
    );
  }
  const version = resolveVersion();
  const assets = collectPrecacheAssets(distDir);
  const tpl = readFileSync(join(here, 'sw.template.js'), 'utf8');
  const out = tpl
    .replaceAll('__BUILD_VERSION__', version)
    .replaceAll('__PRECACHE_ASSETS__', JSON.stringify(assets));
  writeFileSync(join(staticDir, 'sw.js'), out);
  writeFileSync(join(distDir, 'sw.js'), out);
  console.log(`[build-sw] generated sw.js version=${version}, precache=${assets.length} assets`);
  return { version, assets };
}

// 直接执行时生成（package.json 的 build 在 vite build 之后调用）
if (process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1]) {
  generateServiceWorker();
}
