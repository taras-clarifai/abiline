#!/bin/sh
set -eu

task_id=${1:?missing task ID}
if ! printf '%s\n' "$task_id" | grep -Eq '^task_[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$'; then
  printf 'Invalid Abiline task ID\n' >&2
  exit 1
fi

db_name="abi_$(printf '%s' "$task_id" | tr '-' '_')"
createdb -- "$db_name" >&2
printf '{"DB_NAME":"%s"}\n' "$db_name"
