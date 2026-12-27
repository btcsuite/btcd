from pathlib import Path
import hashlib, json, subprocess

here = Path(__file__).resolve().parent
root = here.parents[2]
def run(args, cwd=here):
 return subprocess.check_output(args, cwd=cwd)
subprocess.check_call(['lake','build'],cwd=here)
axioms=run(['lake','env','lean','Check.lean'])
assert axioms == (here/'axioms.txt').read_bytes(), 'axiom audit drifted'
assert b'sorryAx' not in axioms
vectors=run(['lake','exe','vectors'])
assert vectors == (root/'peer/testdata/addrv2-lean-vectors.jsonl').read_bytes(), 'generated vectors are stale'
rows=[json.loads(l) for l in vectors.splitlines()]
assert len(rows)==8 and {r['size'] for r in rows}=={0,1,2,999,1000,1001,2000,5000}
out=run(['go','test','-json','./peer','-run','^TestAddrV2SamplingPreservesDistinctEntries$','-count=1'],root)
events=[json.loads(l) for l in out.splitlines()]
passed=[e for e in events if e.get('Action')=='pass' and e.get('Test')=='TestAddrV2SamplingPreservesDistinctEntries']
subtests=[e for e in events if e.get('Action')=='pass' and e.get('Test','').startswith('TestAddrV2SamplingPreservesDistinctEntries/')]
assert len(passed)==1 and len(subtests)==8, 'missing production replay cases'
print('Five Lean theorems, axiom audit, eight generated rows and eight production subtests passed.')
