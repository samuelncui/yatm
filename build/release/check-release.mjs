// Validate a built archive without executing cross-compiled programs.
import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { readArchive, checkDirectories, sha256File } from './archive-members.mjs';
import { dependencyFiles, frontendFiles } from './package-assets.mjs';

// A caller that already hashed the archive passes its digest so each archive is read for hashing once.
export function checkRelease(archive, digest) {
  const checksum = fs.readFileSync(`${archive}.sha256`, 'utf8').trim();
  assert.equal(checksum, `${digest ?? sha256File(archive)}  ${path.basename(archive)}`);
  const members = readArchive(archive);
  const { files } = members;
  // The packaged installer owns which programs and top-level items an archive holds. The items that are
  // directories have their files checked below.
  const installer = files.get('install-release.sh')?.toString() ?? '';
  const list = pattern => {
    const found = installer.match(pattern);
    assert(found, 'The packaged installer does not list its programs and items');
    return found[1].split(' ');
  };
  const roots = [...list(/^PROGRAMS=\((.+)\)$/m), ...list(/^MANAGED_ITEMS=\("\$\{PROGRAMS\[@\]\}" (.+)\)$/m)]
    .filter(name => !['frontend', 'docs', 'licenses', 'skills', 'templates'].includes(name));
  const documents = ['index', 'install', 'upgrade', 'migration', 'locations', 'library', 'jobs', 'devices', 'tape-scripts', 'read-order', 'cli', 'offline-migration']
    .map(name => `docs/operations/${name}.md`);
  const scripts = ['disc/burn', 'disc/info', 'disc/mount', 'disc/umount', 'tape/encrypt', 'tape/format', 'tape/get_device', 'tape/info', 'tape/mount', 'tape/mount.openltfs', 'tape/umount', 'volume/format', 'volume/format.btrfs-zoned', 'volume/info', 'volume/mount', 'volume/umount'].map(name => `templates/scripts/${name}`);
  const testing = ['encrypt', 'get_device', 'mkfs', 'mount', 'readinfo', 'umount', 'README.md'].map(name => `templates/testing/ltfs-file-backend/${name}`);
  const required = [...roots, ...documents, ...scripts, 'frontend/index.html', 'templates/config.example.yaml',
    'templates/yatm-httpd.service', 'skills/yatm/SKILL.md', 'licenses/dependencies.json', 'licenses/THIRD_PARTY_NOTICES',
    'licenses/golang-exp-mmap.LICENSE', 'licenses/jpt-lkh-amz.LICENSE'];
  for (const name of required) assert(files.has(name), `Required package file missing: ${name}`);
  for (const name of testing) assert(files.has(name), `Required testing adapter missing: ${name}`);
  const allowed = new Set([...required, ...testing, 'licenses/lto-info.LICENSE', 'licenses/react-dnd.LICENSE']);
  // The existing dependency manifest owns copied notices, including Node's license metadata.
  const dependencies = JSON.parse(files.get('licenses/dependencies.json').toString());
  assert(Array.isArray(dependencies), 'Invalid dependency notices manifest');
  if (path.basename(archive).startsWith('yatm-linux-')) {
    for (const [name, version, notices] of [['musl', 'zig-0.17.1', ['COPYRIGHT', 'NOTICE']], ['zig', '0.17.1', ['LICENSE', 'NOTICE']]]) {
      const record = dependencies.find(item => item.kind === 'native' && item.name === name);
      assert(record && record.version === version && notices.every(notice => record.notices?.includes(notice)), `Missing pinned ${name} runtime notices`);
    }
  }
  for (const entry of dependencyFiles(files)) allowed.add(entry);
  const version = files.get('VERSION').toString().trim();
  const commit = files.get('COMMIT').toString().trim();
  assert.match(version, /^v\d+\.\d+\.\d+(?:-[A-Za-z0-9.-]+)?$/);
  assert.match(commit, /^[a-f0-9]{40}$/);
  for (const entry of frontendFiles(files, version, commit)) allowed.add(entry);
  for (const entry of files.keys()) {
    assert(!/(^|\/)(\.git|\.local|node_modules|config\.yaml)(\/|$)|(?:\.log|\.tmp|\.temp|~)$/i.test(entry), `Development/private file in archive: ${entry}`);
    if (entry.startsWith('docs/')) assert(documents.includes(entry), `Unexpected packaged documentation: ${entry}`);
    // Vite owns the flat, hashed asset output. Source maps and arbitrary nested files are not runtime assets.
    assert(allowed.has(entry), `Unexpected archive entry: ${entry}`);
  }
  checkDirectories(members);
  console.log(`Validated ${path.basename(archive)} (${files.size} files; ${commit}).`);
}

if (process.argv[1] && fs.realpathSync(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const archive = process.argv[2];
  assert(archive, 'usage: node check-release.mjs <archive.tar.gz>');
  checkRelease(archive);
}
