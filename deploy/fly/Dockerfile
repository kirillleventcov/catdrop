# The published node, as root: Fly.io mounts a volume owned by root, which the
# image's own user could not write to. Each Fly machine is a virtual machine
# of its own.
FROM ghcr.io/kirillleventcov/catnode:latest
USER 0:0
