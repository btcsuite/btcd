"""Re-sign the existing CSV inputs with the BIP 363 reference.

Use SHRINCS/bips at 19e39029f73ff8a1b096ec67798d8d9675955406.
Run from shrincs with the BIP's bip-0363 directory as the only argument.
Depth-zero keys are a btcd extension. Keep their original stateless
signatures and check them with the new verifier.
"""
import csv
import sys
from pathlib import Path

sys.path.insert(0, sys.argv[1])
from impl import shrincs as s

assert s.FXMSS_INDEX_BITS == 32
for name in ("signatures_valid", "reference_extra"):
    path = Path("testdata", name + ".csv")
    with path.open(newline="") as src:
        rows = list(csv.DictReader(src))
    for row in rows:
        sk, pk, msg, ctx = (bytes.fromhex(row[k]) for k in
                            ("seckey", "pubkey", "message", "ctx"))
        ctr = int(row["state_ctr"]) if row["state_ctr"] else None
        aux = bytes.fromhex(row["opt_rand"]) or None
        if sk[65]:
            sig = s.shrincs_sign(msg, ctx, sk, ctr, aux)
            assert not isinstance(sig, s.Err)
            row["signature"] = sig.hex()
        assert s.shrincs_verify(msg, bytes.fromhex(row["signature"]), ctx, pk)
        if "name" in row:
            row["name"] = row["name"].replace("idx 8 bytes", "idx 4 bytes")
    with path.open("w", newline="") as out:
        writer = csv.DictWriter(out, fieldnames=rows[0].keys())
        writer.writeheader()
        writer.writerows(rows)
