#!/usr/bin/env bash
# Clean stale Chromium/Chrome Singleton lock symlinks left in the non-default CDP profile directory
# after container recreation, host reboot, or unclean shutdown (mirrors upstream default-dir cleanup).
rm -f \
  /config/chrome-profile/SingletonLock \
  /config/chrome-profile/SingletonSocket \
  /config/chrome-profile/SingletonCookie
