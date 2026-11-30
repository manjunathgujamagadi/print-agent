#!/bin/sh
# Builds a .deb that installs print-agent and adds "Print Agent" to the
# applications menu; opening it shows the setup page in the browser.
#   packaging/linux/build-deb.sh dist/print-agent-linux-amd64 amd64 v0.4.0 dist/PrintAgentSetup-linux-amd64.deb
set -eu
bin=$1 arch=$2 version=${3#v} out=$4
here=$(dirname "$0")
root=$(mktemp -d)
chmod 755 "$root"
trap 'rm -rf "$root"' EXIT

install -Dm755 "$bin" "$root/usr/bin/print-agent"
install -Dm644 "$here/print-agent.desktop" "$root/usr/share/applications/print-agent.desktop"
mkdir -p "$root/DEBIAN"
cat > "$root/DEBIAN/control" <<CONTROL
Package: print-agent
Version: $version
Architecture: $arch
Maintainer: Print Agent <noreply@github.com>
Depends: cups-client
Recommends: cups, xdg-utils
Section: utils
Priority: optional
Homepage: https://github.com/manjunathgujamagadi/print-agent
Description: Prints PDF, JPG and PNG files emailed to a mailbox
 Print Agent watches a mailbox and prints the attachments of every new email
 on a printer of this computer. After installing, open "Print Agent" from the
 applications menu to choose the printer and the mailbox.
CONTROL
dpkg-deb -Zxz --root-owner-group --build "$root" "$out"
