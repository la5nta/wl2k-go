#!/bin/sh
# Run the normal vet checks, except for stdmethods in fbb. The legacy
# Message.ReadFrom signature cannot change without breaking callers.
set -eu

cd "$(dirname "$0")/.."
fbb_package=$(go list ./fbb)
all_packages=$(go list ./...)

go vet -stdmethods=false "$fbb_package"

set --
for package in $all_packages; do
	if [ "$package" != "$fbb_package" ]; then
		set -- "$@" "$package"
	fi
done
if [ "$#" -gt 0 ]; then
	go vet "$@"
fi
