#!/bin/bash

set -e

exec "${LLGO:-llgo}" lldb "$@"
