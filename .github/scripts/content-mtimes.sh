#!/bin/sh
# Give every tracked file and directory of a fresh checkout an mtime derived from
# its git object id: equal content gets an equal mtime in every checkout, and
# changed content gets a new one.
#
# Why: `go test` caches a passing package result only while every file the test
# opened keeps its size and mtime. A checkout writes every file with the current
# time, so on CI no test that reads testdata, golden files, or sources could ever
# be served from the restored cache. Run right after checkout; working-tree edits
# are not reflected because the ids come from the index and HEAD.
#
# Usage: sh .github/scripts/content-mtimes.sh [checkout-dir]
set -eu
cd "${1:-.}"
# 946684800 is 2000-01-01T00:00:00Z; 7 hex digits of the id spread mtimes over ~8.5 years.
{
	git ls-files -s -z
	git ls-tree -r -d -z HEAD
	printf '040000 tree %s\t.\0' "$(git rev-parse 'HEAD^{tree}')"
} | perl -0 -ne '
	chomp;
	# ls-files: "<mode> <id> <stage>\t<path>"; ls-tree: "<mode> tree <id>\t<path>".
	my ($mode, $id, $path) = /^(\d+) (?:tree )?([0-9a-f]+)(?: \d)?\t(.*)$/s or die "unexpected entry: $_\n";
	next if $mode eq "120000" || $mode eq "160000";   # symlinks and submodules
	next unless -e $path;                             # sparse or partial checkouts
	my $time = 946684800 + hex(substr($id, 0, 7));
	utime($time, $time, $path) or die "utime $path: $!\n";
'
