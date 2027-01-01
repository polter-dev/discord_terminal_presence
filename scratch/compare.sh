probe() {
  echo "######## $1"
  timeout 180 docker run --rm -v /tmp/w:/w:ro -v "$PWD/scratch:/scratch:ro" "$1" sh -c "($2) > /tmp/install.log 2>&1 || tail -3 /tmp/install.log; sh /scratch/probe.sh" || echo "FAILED $1"
}
apt='apt-get update && apt-get install -y --no-install-recommends fish'
probe debian:12 "$apt"
probe ubuntu:24.04 "$apt"
probe debian:13 "$apt"
probe ubuntu:25.10 "$apt"
probe fedora:43 'dnf install -y fish diffutils'
probe ubuntu:26.04 "$apt"
