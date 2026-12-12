#!/bin/sh
# Use the same toolchain as CI so the embedded dex can be verified.
set -eu
cd "$(dirname "$0")"
SDK=${ANDROID_HOME:-${ANDROID_SDK_ROOT:-$HOME/Android/Sdk}}
JAR="$SDK/platforms/android-36/android.jar"
D8="$SDK/build-tools/36.0.0/d8"
if ! javac -version 2>&1 | grep -q '^javac 17\.' || ! test -f "$JAR" || ! test -x "$D8"; then
    echo "Install JDK 17, Android platform 36 and build-tools 36.0.0" >&2
    exit 1
fi
OUT=$(mktemp -d)
trap 'rm -rf "$OUT"' EXIT
mkdir -p "$OUT/classes" "$OUT/stubs"
javac -source 11 -target 11 -nowarn -classpath "$JAR" -d "$OUT/stubs" stubs/android/content/*.java
javac -source 11 -target 11 -nowarn -classpath "$JAR:$OUT/stubs" -d "$OUT/classes" src/dev/uclip/*.java
"$D8" --release --min-api 29 --lib "$JAR" --classpath "$OUT/stubs" --output "$OUT" "$OUT"/classes/dev/uclip/*.class
cp "$OUT/classes.dex" ../uclip-server.dex
echo "wrote internal/android/uclip-server.dex"
