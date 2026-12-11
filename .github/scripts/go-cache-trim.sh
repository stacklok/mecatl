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
# the marker; Go refreshes an entry's mtime when it uses one older than an hour,
# so after the job the entries not newer than the marker are the unused ones,
# and `trim` deletes them. Two hours, not an older time, keeps Go's own 5-day
# trim from deleting entries the job has not reached yet.
set -eu
[ "$#" -eq 3 ] || { echo "usage: $0 mark|trim <gocache> <marker>" >&2; exit 2; }
mode=$1 cache=$2 marker=$3
case "$mode" in
mark)
	# A restore miss leaves no cache directory; the job's build creates it, and
	# trim then keeps everything newer than the marker.
	mkdir -p "$cache"
	find "$cache" -type f -exec perl -e '$t = time - 7200; utime($t, $t, @ARGV) == @ARGV or die "utime: $!\n"' {} +
	# The marker must be strictly newer than every aged entry.
	sleep 1
	: >"$marker"
	;;
trim)
	[ -f "$marker" ] || { echo "go-cache-trim: missing marker $marker" >&2; exit 1; }
	[ -d "$cache" ] || { echo "go-cache-trim: no cache at $cache, nothing to trim"; exit 0; }
	before=$(du -sk "$cache" | cut -f1)
	# trim.txt records Go's own trim schedule; keep it whatever its mtime.
	find "$cache" -type f ! -name trim.txt ! -newer "$marker" -exec rm -f {} +
	find "$cache" -mindepth 1 -type d -empty -delete
	echo "go-cache-trim: ${before} KiB -> $(du -sk "$cache" | cut -f1) KiB"
	;;
*)
	echo "usage: $0 mark|trim <gocache> <marker>" >&2
	exit 2
	;;
esac
