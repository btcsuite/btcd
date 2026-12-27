#!/bin/sh
# Runs TLC on every configuration and compares the outcome with expected.txt.
# The canary configurations each switch off one rule and must fail, which shows
# that the invariants notice.
#
# TLA_JAR names the tla2tools.jar to use.
set -u
cd "$(dirname "$0")"
jar=${TLA_JAR:?set TLA_JAR to the path of tla2tools.jar}
out=$(mktemp -d)
trap 'rm -rf "$out"' EXIT
# Newer versions of TLC leave a trace next to the model.
cp ./*.tla ./*.cfg "$out"
status=0
while read -r name want module; do
	(cd "$out" && java -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers auto -deadlock \
		-metadir "$out/$name" -config "$name.cfg" "${module:-FilterStore}.tla" \
		>"$out/$name.log" 2>&1)
	got=pass
	if inv=$(grep -o "Invariant [A-Za-z]* is violated" "$out/$name.log"); then
		got=$(echo "$inv" | cut -d' ' -f2)
	elif ! grep -q "No error has been found" "$out/$name.log"; then
		got=error
		cat "$out/$name.log"
	fi
	states=$(grep "distinct states found" "$out/$name.log" | tail -1)
	echo "$name: $got ($states)"
	if [ "$got" != "$want" ]; then
		echo "$name: want $want"
		status=1
	fi
done <expected.txt
exit $status
