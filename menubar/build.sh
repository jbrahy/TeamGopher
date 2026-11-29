#!/bin/zsh
# Build TeamGopherMenu.app next to this script. Usage: menubar/build.sh
set -e
cd "$(dirname "$0")"
APP=TeamGopherMenu.app
rm -rf -- "${APP:?}"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp gopher.png "$APP/Contents/Resources/gopher.png"
swiftc -O -o "$APP/Contents/MacOS/TeamGopherMenu" main.swift
cp Info.plist "$APP/Contents/Info.plist"
# The app finds burrow/deploy/local/compose.yaml through this path. Rebuild after moving the checkout.
plutil -insert TeamGopherRoot -string "$(cd .. && pwd)" "$APP/Contents/Info.plist"
codesign --force --sign - "$APP"
echo "built $PWD/$APP"
