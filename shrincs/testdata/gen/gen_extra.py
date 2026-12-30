# Generate the original extra vectors using SHRINCS/shrincs-bip at d1c8fdcb6afe.
# Run gen_extra.py <bip-repo> testdata/reference_extra.csv from shrincs, then
# run refresh.py with the BIP 363 reference to update the index encoding.
import csv, sys
sys.path.insert(0, sys.argv[1])
from impl import shrincs as s

def keygen(tag, shape, depth):
    seed = s.sha256(tag + b"1") + s.sha256(tag + b"2")
    kp = s.shrincs_keygen(seed[:48], bytes([shape, depth]))
    assert not isinstance(kp, s.Err)
    return kp

U, B = s.FXMSS_SHAPE_UNBALANCED, s.FXMSS_SHAPE_BALANCED
keys = {
    'u255': keygen(b"extra-u255", U, 255),
    'u70': keygen(b"extra-u70", U, 70),
    'b8': keygen(b"extra-b8", B, 8),
    'b1': keygen(b"extra-b1", B, 1),
    'u1': keygen(b"extra-u1", U, 1),
    'u0': keygen(b"extra-u0", U, 0),
    'b0': keygen(b"extra-b0", B, 0),
    'b9': keygen(b"extra-b9", B, 9),
    'b10': keygen(b"extra-b10", B, 10),
    'b12': keygen(b"extra-b12", B, 12),
}
ctx = b"bitcoin-tx"
long_msg = bytes(range(256)) * 3
cases = [
    # name, key, msg, ctx, ctr, opt_rand
    ('u255 first leaf ctx', 'u255', b"hello", ctx, 0, None),
    ('u255 ctr 7 boundary idx 1 byte', 'u255', b"m", b"", 7, None),
    ('u255 ctr 8 idx 2 bytes', 'u255', b"m", b"", 8, None),
    ('u255 ctr 63 idx 8 bytes', 'u255', b"m", b"", 63, None),
    ('u255 ctr 64 idx 8 bytes', 'u255', b"m", b"", 64, None),
    ('u255 ctr 254 penultimate', 'u255', long_msg, ctx, 254, None),
    ('u255 ctr 255 last leaf', 'u255', b"", b"", 255, None),
    ('u255 ctr 256 falls back', 'u255', b"x", b"", 256, None),
    ('u70 ctr 70 last', 'u70', b"x", b"\xff" * 255, 70, None),
    ('b8 first', 'b8', b"abc", ctx, 0, None),
    ('b8 last', 'b8', b"abc", ctx, 255, None),
    ('b8 ctr 200', 'b8', long_msg, b"", 200, None),
    ('b8 beyond falls back', 'b8', b"abc", ctx, 256, bytes(range(16))),
    ('b1 ctr 1', 'b1', b"abc", b"", 1, None),
    ('u1 ctr 0', 'u1', b"abc", b"", 0, None),
    ('u1 ctr 1', 'u1', b"abc", b"", 1, None),
    ('u0 always stateless', 'u0', b"abc", b"", 0, None),
    ('b0 always stateless', 'b0', b"abc", b"", 0, None),
    ('stateless hedged ctx', 'b8', long_msg, ctx, None, bytes([0xa5] * 16)),
    ('stateless empty', 'u255', b"", b"", None, None),
    ('b9 ctr 256 idx low byte zero', 'b9', b"m", b"", 256, None),
    ('b10 ctr 677', 'b10', b"m", ctx, 677, None),
    ('b12 last', 'b12', long_msg, b"", 4095, None),
]
rows = []
for name, k, msg, c, ctr, rnd in cases:
    sk, pk = keys[k]
    sig = s.shrincs_sign(msg, c, sk, ctr, rnd)
    assert not isinstance(sig, s.Err), name
    assert s.shrincs_verify(msg, sig, c, pk), name
    rows.append([name, sk.hex(), pk.hex(), msg.hex(), c.hex(),
                 '' if rnd is None else rnd.hex(),
                 '' if ctr is None else ctr, sig.hex()])
    print(name, len(sig), flush=True)

with open(sys.argv[2], 'w', newline='') as fh:
    w = csv.writer(fh)
    w.writerow(['name', 'seckey', 'pubkey', 'message', 'ctx', 'opt_rand', 'state_ctr', 'signature'])
    w.writerows(rows)
