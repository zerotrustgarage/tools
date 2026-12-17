import assert from 'node:assert/strict';
import { test } from 'node:test';
import { inventory } from './metadata.mjs';

const external = { Path: 'example.org/library', Version: 'v1.2.3', Sum: 'h1:source-checksum' };
const local = { Path: 'github.com/zerotrustgarage/tools/tftp', Version: 'v0.0.0', Replace: { Path: '../', Version: '(devel)' } };
function info(deps, goos = 'windows', goarch = 'amd64') {
  return { GoVersion: 'go1.26.10', Path: 'github.com/zerotrustgarage/tools/tftp/app', Deps: deps,
    Settings: [{ Key: 'GOOS', Value: goos }, { Key: 'GOARCH', Value: goarch }] };
}
test('the SBOM includes both binaries, shared modules once, runtime and the local engine', () => {
  const { bom, modules } = inventory([['ZTGTFTP.exe', info([external, local])], ['ztg-tftp.exe', info([external])]], '0.4.0');
  assert.equal(modules.length, 1);
  assert.equal(bom.components.filter(c => c.name === external.Path).length, 1);
  assert.equal(bom.components.find(c => c.name === local.Path).version, '0.4.0');
  const refs = new Set(['ztg-tftp', ...bom.components.map(c => c['bom-ref'])]);
  for (const dep of bom.dependencies) {
    assert.ok(refs.has(dep.ref));
    for (const ref of dep.dependsOn) assert.ok(refs.has(ref));
  }
  assert.equal(bom.dependencies[0].dependsOn.length, 2);
  assert.ok(bom.components.some(c => c.name === 'Go'));
});
test('unreviewed replacements, unpinned sources and conflicting checksums fail closed', () => {
  for (const dep of [{ ...external, Replace: { Path: '/tmp/other' } }, { Path: external.Path }]) {
    assert.throws(() => inventory([['ZTGTFTP.exe', info([dep])]], '0.4.0'));
  }
  assert.throws(() => inventory([['ZTGTFTP.exe', info([external])], ['ztg-tftp.exe', info([{ ...external, Sum: 'different' }])]], '0.4.0'), /conflicting/);
});
test('a binary for another platform is refused', () => {
  const wrong = info([]);
  wrong.Settings[0].Value = 'linux';
  assert.throws(() => inventory([['ZTGTFTP.exe', wrong]], '0.4.0'), /windows\/amd64/);
});
test('Linux packages are inventoried per architecture and never mixed', () => {
  const { bom } = inventory([['ztg-tftp-desktop', info([external, local], 'linux', 'arm64')], ['ztg-tftp', info([local], 'linux', 'arm64')]], '0.4.0', 'linux/arm64');
  assert.deepEqual(bom.dependencies[0].dependsOn, ['binary:ztg-tftp', 'binary:ztg-tftp-desktop']);
  assert.throws(() => inventory([['ztg-tftp', info([], 'linux', 'amd64')]], '0.4.0', 'linux/arm64'), /linux\/arm64/);
  assert.throws(() => inventory([['ztg-tftp', info([], 'linux', 'arm64')]], '0.4.0', 'linux/riscv64'), /unknown platform/);
});
