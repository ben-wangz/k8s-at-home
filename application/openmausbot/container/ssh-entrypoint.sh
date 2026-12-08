#!/bin/sh
set -eu
umask 077

authorized_keys=/etc/openmausbot/ssh-authorized/authorized_keys
host_key_dir=/data/.openmausbot-ssh
host_key="$host_key_dir/ssh_host_ed25519_key"
config=/etc/openmausbot/sshd_config

if [ ! -f "$authorized_keys" ] || [ ! -r "$authorized_keys" ]; then
    echo 'OpenMausBot SSH requires a readable authorized_keys file staged by the ssh-authorized-keys init container.' >&2
    exit 1
fi

if [ -L "$host_key_dir" ] || [ -L "$host_key" ]; then
    echo 'OpenMausBot SSH requires a regular host key and directory on the workspace volume.' >&2
    exit 1
fi
install -d -m 0700 "$host_key_dir"

if [ ! -e "$host_key" ]; then
    (
        staging_dir=$(mktemp -d "$host_key_dir/.host-key.XXXXXX")
        trap 'rm -f "$staging_dir/key" "$staging_dir/key.pub"; rmdir "$staging_dir"' EXIT
        /usr/bin/ssh-keygen -q -t ed25519 -N '' -C '' -f "$staging_dir/key"
        mv -nT "$staging_dir/key" "$host_key"
    )
fi

if [ ! -f "$host_key" ] || [ ! -r "$host_key" ]; then
    echo 'OpenMausBot SSH could not read its host key on the workspace volume.' >&2
    exit 1
fi
chmod 0600 "$host_key"
/usr/sbin/sshd -t -f "$config"
if [ "${1:-}" = --check ]; then
    exit 0
fi
exec /usr/sbin/sshd -D -e -f "$config"
