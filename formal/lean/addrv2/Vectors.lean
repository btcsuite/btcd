import Spec

def main : IO Unit := do
  for size in [0, 1, 2, 999, 1000, 1001, 2000, 5000] do
    let xs := (List.range size).toArray
    let choices := [(0, size - 1), (size / 2, 0), (0, 0)]
    let sample := (AddrV2.shuffle xs choices).toList.take 1000
    let count := sample.length
    let distinct := decide sample.Nodup
    IO.println ("{\"kind\":\"sample\",\"size\":" ++ toString size ++
      ",\"count\":" ++ toString count ++ ",\"distinct\":" ++ toString distinct ++ "}")
