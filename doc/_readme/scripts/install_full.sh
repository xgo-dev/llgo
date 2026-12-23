# shellcheck disable=all
git clone https://github.com/xgo-dev/llgo.git
cd llgo
go install -v ./cmd/...
go install -v ./chore/...  # compile all tools except pydump
go install -C ./chore/check_std_symbols .
