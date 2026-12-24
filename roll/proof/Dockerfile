FROM ubuntu:24.04
RUN apt-get update -q && DEBIAN_FRONTEND=noninteractive apt-get install -yq --no-install-recommends systemd systemd-sysv dbus curl sudo python3 iproute2 iptables \
  procps util-linux openssl ca-certificates openssh-server openssh-client git perl uuid-runtime nodejs npm >/dev/null && npm install -g --silent @anthropic-ai/claude-code@2.1.357 @openai/codex@0.177.4 && \
  useradd -m -s /bin/bash ubuntu 2>/dev/null; echo 'ubuntu ALL=(ALL) NOPASSWD:ALL' > /etc/sudoers.d/ubuntu
# A made-up authority that says it is the providers. Everything in here believes it, and nothing outside does.
RUN mkdir -p /etc/made-up /run/sshd && cd /etc/made-up && openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=made-up authority" -keyout ca.key -out ca.pem 2>/dev/null && \
  printf 'subjectAltName=DNS:api.anthropic.com,DNS:claude.ai,DNS:console.anthropic.com,DNS:platform.claude.com,DNS:api.openai.com,DNS:auth.openai.com,DNS:chatgpt.com' > names && \
  openssl req -newkey rsa:2048 -nodes -subj "/CN=providers" -keyout key.pem -out csr 2>/dev/null && openssl x509 -req -in csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 30 -extfile names -out cert.pem 2>/dev/null && \
  cp ca.pem /usr/local/share/ca-certificates/made-up.crt && update-ca-certificates >/dev/null 2>&1 && systemctl enable ssh >/dev/null 2>&1; true
CMD ["/sbin/init"]
