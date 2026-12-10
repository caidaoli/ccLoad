#!/usr/bin/env bash
set -euo pipefail

python3 -m unittest discover -s .github/scripts -p 'test_update_homebrew.py'

export HOMEBREW_NO_AUTO_UPDATE=1
export HOMEBREW_NO_INSTALL_CLEANUP=1
brew tap --custom-remote caidaoli/ccload "$GITHUB_WORKSPACE"
brew install caidaoli/ccload/ccload
brew test caidaoli/ccload/ccload
