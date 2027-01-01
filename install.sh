#!/bin/sh
# Install routerd and the router CLI from a GitHub release, on Linux or macOS:
#
#   curl -fsSL https://raw.githubusercontent.com/arhammahajan/router/main/install.sh | sh
#
# Run it again to upgrade. It never touches your config and needs no root.
# Settings, as environment variables of sh:
#
#   ROUTER_VERSION       release to install, such as 0.2.0 (default: the latest)
#   ROUTER_INSTALL_DIR   where the binaries go (default: ~/.local/bin)
#   ROUTER_DOWNLOAD_URL  where SHA256SUMS and the archives are, instead of GitHub
set -eu

repo=https://github.com/arhammahajan/router

fail() {
	echo "install.sh: $*" >&2
	exit 1
}

find_target() {
	os=$(uname -s)
	arch=$(uname -m)
	case $os in
	Linux) os=linux ;;
	Darwin)
		os=darwin
		# An Intel shell on Apple silicon reports x86_64.
		if [ "$(sysctl -n sysctl.proc_translated 2>/dev/null || true)" = 1 ]; then
			arch=arm64
		fi
		;;
	*) fail "$os is not supported, only Linux and macOS" ;;
	esac
	case $arch in
	x86_64 | amd64) arch=amd64 ;;
	aarch64 | arm64) arch=arm64 ;;
	*) fail "$arch is not supported, only x86-64 and ARM64" ;;
	esac
	target=$os-$arch
}

sha256() {
	if command -v sha256sum >/dev/null; then
		sha256sum "$1"
	else
		shasum -a 256 "$1"
	fi | cut -d ' ' -f 1
}

# Everything runs from main, so a download cut short runs nothing.
main() {
	bin_dir=${ROUTER_INSTALL_DIR:-$HOME/.local/bin}
	doc_dir=${XDG_DATA_HOME:-$HOME/.local/share}/router
	config=${XDG_CONFIG_HOME:-$HOME/.config}/router/router.toml
	version=${ROUTER_VERSION:-}
	version=${version#v}

	command -v curl >/dev/null || fail "curl is required"
	find_target
	if [ -n "${ROUTER_DOWNLOAD_URL:-}" ]; then
		url=${ROUTER_DOWNLOAD_URL%/}
	elif [ -n "$version" ]; then
		url=$repo/releases/download/v$version
	else
		url=$repo/releases/latest/download
	fi

	# Working inside bin_dir makes the final move atomic, so a running router
	# is never half overwritten.
	mkdir -p "$bin_dir" || fail "cannot create $bin_dir"
	tmp=$(mktemp -d "$bin_dir/.router-install.XXXXXX") || fail "cannot write to $bin_dir"
	trap 'rm -rf "$tmp"' EXIT
	trap 'exit 130' INT
	trap 'exit 143' TERM

	curl -fsSL --retry 3 -o "$tmp/SHA256SUMS" "$url/SHA256SUMS" ||
		fail "no release${version:+ $version} found at $url (see $repo/releases)"
	line=$(grep -e "-$target\.tar\.gz\$" "$tmp/SHA256SUMS") ||
		fail "this release has no build for $target"
	archive=${line##* }

	echo "Downloading $archive"
	progress=-sS
	if [ -t 2 ]; then
		progress=--progress-bar
	fi
	curl -fL $progress --retry 3 -o "$tmp/archive.tar.gz" "$url/$archive" ||
		fail "could not download $url/$archive"
	[ "$(sha256 "$tmp/archive.tar.gz")" = "${line%% *}" ] ||
		fail "$archive does not match its checksum; nothing was installed"

	mkdir "$tmp/files"
	tar -xzf "$tmp/archive.tar.gz" -C "$tmp/files" --strip-components=1
	if ! installed=$("$tmp/files/routerd" --version) || ! "$tmp/files/router" version >/dev/null; then
		fail "the $target build does not run here; nothing was installed. It needs glibc 2.34 or newer on Linux (not Alpine), or macOS 13 or newer"
	fi

	mkdir -p "$doc_dir"
	mv -f "$tmp/files/routerd" "$tmp/files/router" "$bin_dir/"
	mv -f "$tmp/files/"* "$doc_dir/"
	echo "Installed $installed and the router CLI in $bin_dir"

	case :$PATH: in
	*:"$bin_dir":*) ;;
	*)
		echo
		echo "$bin_dir is not in your PATH. Add this to your shell profile:"
		echo "  export PATH=\"$bin_dir:\$PATH\""
		;;
	esac

	echo
	if [ -f "$config" ]; then
		echo "If the router is running, switch to this version with: router restart"
	else
		echo "Next, create a config and edit its keys and providers:"
		echo "  mkdir -p \"$(dirname "$config")\""
		echo "  cp \"$doc_dir/config.example.toml\" \"$config\""
		echo "Then run: router start"
		echo "Every setting: $repo/blob/main/docs/configuration.md"
	fi
}

main
