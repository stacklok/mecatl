#!/bin/sh
# Keep a restored Go build cache down to the entries one CI job used.
#
#   go-cache-trim.sh mark <gocache> <marker>   right after the cache restore
#   go-cache-trim.sh trim <gocache> <marker>   right before the cache save
#
# Use it only on a cache family that one job saves: the trim keeps that job's
# entries and drops every other job's.
#
# Why: restored caches are saved again with everything they held, so each
# family grows with every commit until the repository's 10 GB quota evicts
# entries other jobs need. `mark` ages every entry to two hours ago and writes
# a marker one minute old; Go refreshes an entry's mtime when it uses one older
# than an hour, so after the job the entries not newer than the marker are the
# unused ones, and `trim` deletes them. Two hours, not an older time, keeps Go's
# own 5-day trim from deleting entries the job has not reached yet.
#
# Like Go's own trim, only the `<hh>/<hash>-a` and `<hh>/<hash>-d` entries are
# touched. A cached executable (go run, go tool) is a `<hash>-d` directory whose
# mtime Go refreshes, not the binary's inside it; trim.txt, README, and fuzz/
# stay as they are.
set -eu
[ "$#" -eq 3 ] || { echo "usage: $0 mark|trim <gocache> <marker>" >&2; exit 2; }
mode=$1 cache=$2 marker=$3
entries() {
	find "$cache" -mindepth 2 -maxdepth 2 -path "$cache/[0-9a-f][0-9a-f]/*" \( -name '*-a' -o -name '*-d' \) "$@"
}
case "$mode" in
mark)
	# A restore miss leaves no cache directory; the job's build creates it, and
	# trim then keeps everything newer than the marker.
	mkdir -p "$cache"
	entries -exec perl -e '$t = time - 7200; utime($t, $t, @ARGV) == @ARGV or die "utime: $!\n"' {} +
	# One minute old: newer than every aged entry, and older than any entry the
	# job writes or refreshes even on a filesystem with 1-second mtimes.
	: >"$marker"
	perl -e '$t = time - 60; utime($t, $t, $ARGV[0]) or die "utime: $!\n"' "$marker"
	;;
trim)
	[ -f "$marker" ] || { echo "go-cache-trim: missing marker $marker" >&2; exit 1; }
	[ -d "$cache" ] || { echo "go-cache-trim: no cache at $cache, nothing to trim"; exit 0; }
	before=$(du -sk "$cache" | cut -f1)
	entries ! -newer "$marker" -exec rm -rf {} +
	echo "go-cache-trim: ${before} KiB -> $(du -sk "$cache" | cut -f1) KiB"
	;;
*)
	echo "usage: $0 mark|trim <gocache> <marker>" >&2
	exit 2
	;;
esac
