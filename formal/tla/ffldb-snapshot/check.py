from pathlib import Path
import hashlib
import json
import os
import re
import shutil
import subprocess
import tempfile

here = Path(__file__).resolve().parent
root = here.parents[2]
tool_sha = '936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88'
jar = Path(os.environ.get('TLA2TOOLS_JAR', str(Path.home() / '.cache/btcd-models/tla2tools-1.7.4.jar')))
if not jar.exists():
    jar.parent.mkdir(parents=True, exist_ok=True)
    subprocess.check_call(['curl', '-fsSL', 'https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar', '-o', str(jar)])
assert hashlib.sha256(jar.read_bytes()).hexdigest() == tool_sha, 'TLA+ tool checksum mismatch'
java = os.environ.get('JAVA', shutil.which('java'))
assert java, 'Java 17+ must be available'
values = {'addition': (0, 1), 'update': (1, 2), 'deletion': (1, 0)}
rows = [line.split() for line in (here / 'expected.txt').read_text().splitlines()]
assert len(rows) == 9
assert {(s, v) for s, v, _ in rows} == {(s, v) for s in values for v in ['Baseline', 'Locked', 'UnlockedCanary']}
for scenario, version, expected in rows:
    assert expected == ('holds' if version == 'Locked' else 'violated')
    before, committed = values[scenario]
    with tempfile.TemporaryDirectory(prefix='btcd-snapshot-model-') as tmp:
        scratch = Path(tmp)
        config = scratch / 'run.cfg'
        config.write_text('CONSTANTS Version = "' + version + '"\nBefore = ' + str(before) + '\nCommitted = ' + str(committed) + '\nSPECIFICATION Spec\nINVARIANT CapturedValueCorrect\n')
        result = subprocess.run([java, '-Xmx256m', '-Djava.io.tmpdir=' + tmp, '-cp', str(jar), 'tlc2.TLC', '-deadlock', '-cleanup', '-workers', '1', '-metadir', str(scratch / 'meta'), '-config', str(config), 'Snapshots'], cwd=here, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=60)
        if expected == 'holds':
            ok = result.returncode == 0 and 'Model checking completed. No error has been found.' in result.stdout
        else:
            ok = result.returncode != 0 and 'Invariant CapturedValueCorrect is violated' in result.stdout
        if not ok:
            raise SystemExit(result.stdout)
        print(' '.join([scenario, version, expected]), 'matched', flush=True)


def go_test(arguments):
    result = subprocess.run(['go', 'test', '-json', *arguments, './database/ffldb', '-count=1'], cwd=root, text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=120)
    events = []
    for line in result.stdout.splitlines():
        try:
            events.append(json.loads(line))
        except json.JSONDecodeError:
            pass
    return result, events


result, events = go_test(['-run', '^TestSnapshot(RetainsCachedGeneration|ErrorUnlocksCache)$'])
passed = {e.get('Test') for e in events if e.get('Action') == 'pass'}
assert result.returncode == 0 and {'TestSnapshotRetainsCachedGeneration', 'TestSnapshotErrorUnlocksCache'} <= passed, result.stdout

source_file = root / 'database/ffldb/dbcache.go'
current = source_file.read_text()
prefix = '\t// Keep disk and cache generations together until both are captured.\n\tc.cacheLock.RLock()\n\tdefer c.cacheLock.RUnlock()\n\n'
assert current.count(prefix) == 1
baseline = current.replace(prefix, '', 1)
needle = '\tcacheSnapshot := &dbCacheSnapshot{'
assert baseline.count(needle) == 1
baseline = baseline.replace(needle, '\tc.cacheLock.RLock()\n' + needle, 1)
needle = '\treturn cacheSnapshot, nil'
assert baseline.count(needle) == 1
baseline = baseline.replace(needle, '\tc.cacheLock.RUnlock()\n' + needle, 1)

for name, source in [('baseline', baseline), ('locked', current)]:
    with tempfile.TemporaryDirectory(prefix='btcd-snapshot-replay-') as tmp:
        scratch = Path(tmp)
        needle = 'dbSnapshot, err := c.ldb.GetSnapshot()'
        assert source.count(needle) == 1
        instrumented = source.replace(needle, needle + '\n\tif err == nil && testAfterSnapshot != nil { testAfterSnapshot() }', 1)
        needle = '\tc.cacheLock.Lock()\n\tc.cachedKeys = treap.NewImmutable()\n\tc.cachedRemove = treap.NewImmutable()'
        assert instrumented.count(needle) == 1
        instrumented = instrumented.replace(needle, '\tif testBeforeClear != nil { testBeforeClear() }\n' + needle, 1)
        instrumented += '\n// These scheduling hooks exist only in the verification overlay.\nvar testAfterSnapshot func()\nvar testBeforeClear func()\n'
        generated = scratch / 'dbcache.go'
        generated.write_text(instrumented)
        overlay = scratch / 'overlay.json'
        overlay.write_text(json.dumps({'Replace': {str(source_file): str(generated), str(root / 'database/ffldb/schedule_probe_test.go'): str(here / 'schedule_probe_test.go.in')}}))
        args = ['-overlay=' + str(overlay), '-run', '^TestSnapshotFlushOverlap$']
        if name == 'locked':
            args.append('-race')
        result, events = go_test(args)
        children = [e for e in events if e.get('Test', '').startswith('TestSnapshotFlushOverlap/') and e.get('Action') == ('pass' if name == 'locked' else 'fail')]
        output = ''.join(e.get('Output', '') for e in events)
        if name == 'locked':
            ok = result.returncode == 0 and len(children) == 3 and output.count('clear_blocked_by_snapshot=true') == 3
        else:
            ok = result.returncode != 0 and len(children) == 3 and output.count('snapshot contains wrong committed generation') == 3
        assert ok, result.stdout
        print(name, 'instrumented production overlap matched all three cases', flush=True)

print('Nine exact model expectations, lifecycle controls and both production overlap controls passed.')
