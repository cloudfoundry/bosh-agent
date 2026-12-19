#!/bin/bash
echo "$(date +%T.%N) web post-start server.ready=$(test -e /var/vcap/data/web/server.ready && echo yes || echo no) db.ready=$(test -e /var/vcap/data/systemd-supervisor/db.ready && echo yes || echo no)" >> /var/vcap/sys/log/web/hooks.log
