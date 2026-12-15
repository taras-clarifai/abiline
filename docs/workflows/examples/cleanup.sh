#!/bin/sh
set -eu

: "${DB_NAME:?missing DB_NAME}"
if ! printf '%s\n' "$DB_NAME" | grep -Eq '^abi_task_[0-9a-f]{8}(_[0-9a-f]{4}){3}_[0-9a-f]{12}$'; then
  printf 'Invalid Abiline database name\n' >&2
  exit 1
fi

dropdb --if-exists -- "$DB_NAME"
