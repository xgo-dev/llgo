#!/bin/bash

set -euo pipefail

if [[ $# -eq 0 ]]; then
	echo "usage: $0 ./test/std/package [...]" >&2
	exit 2
fi

root_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
test_root="${root_dir}/test"
test_pkgs=("$@")

go_list() {
	(
		cd "${test_root}"
		if [[ -n "${LLGO_TEST_MODFILE:-}" ]]; then
			command go list "-modfile=${LLGO_TEST_MODFILE}" "$@"
		else
			command go list "$@"
		fi
	)
}

normalize_pkg_arg() {
	local arg=$1
	case "${arg}" in
		./test/std/*) printf './std/%s\n' "${arg#./test/std/}" ;;
		test/std/*) printf './std/%s\n' "${arg#test/std/}" ;;
		*) printf '%s\n' "${arg}" ;;
	esac
}

import_paths=()
stems=()
groups=()
max_group=0
for test_pkg in "${test_pkgs[@]}"; do
	norm_pkg="$(normalize_pkg_arg "${test_pkg}")"
	package_info="$(go_list -tags=llgo -f '{{.ImportPath}} {{.Dir}}' "${norm_pkg}")"
	read -r import_path package_dir <<<"${package_info}"
	case "${import_path}" in
		github.com/xgo-dev/llgo/test/std/*) ;;
		*)
			echo "not a test/std package: ${test_pkg}" >&2
			exit 2
			;;
	esac
	stem="$(basename "${package_dir}").test"
	group=0
	for i in "${!stems[@]}"; do
		if [[ "${stems[$i]}" == "${stem}" ]]; then
			group=$((group + 1))
		fi
	done
	import_paths+=("${import_path}")
	stems+=("${stem}")
	groups+=("${group}")
	if (( group > max_group )); then
		max_group="${group}"
	fi
done

# Keep the unique package in its own compiler invocation.
for i in "${!import_paths[@]}"; do
	if [[ "${import_paths[$i]}" == "github.com/xgo-dev/llgo/test/std/unique" ]]; then
		max_group=$((max_group + 1))
		groups[i]="${max_group}"
	fi
done

llgo_cmd="${LLGO:-llgo}"
if [[ "${llgo_cmd}" == */* && "${llgo_cmd}" != /* ]]; then
	llgo_cmd="$(cd "$(dirname "${llgo_cmd}")" && pwd)/$(basename "${llgo_cmd}")"
fi
runner_source="${root_dir}/dev/test_std_buildmodes/runner.c"

runtime_libs=(-lpthread -lm)
if [[ "$(uname -s)" == Darwin ]]; then
	runtime_libs+=(-lresolv -framework CoreFoundation -framework Security)
else
	runtime_libs+=(-ldl)
fi

work_dir="$(mktemp -d "${root_dir}/.std-buildmodes.XXXXXX")"
trap 'rm -rf "${work_dir}"' EXIT

for mode in c-shared c-archive; do
	for ((group = 0; group <= max_group; group++)); do
		group_imports=()
		for i in "${!import_paths[@]}"; do
			if [[ "${groups[$i]}" -eq "${group}" ]]; then
				group_imports+=("${import_paths[$i]}")
			fi
		done
		if [[ "${#group_imports[@]}" -eq 0 ]]; then
			continue
		fi
		echo "==> ${mode}: compile ${#group_imports[@]} test package(s)"
		(
			cd "${test_root}"
			if [[ -n "${LLGO_TEST_MODFILE:-}" ]]; then
				"${llgo_cmd}" test -c -buildmode="${mode}" \
					"-modfile=${LLGO_TEST_MODFILE}" \
					-o "${work_dir}/" "${group_imports[@]}"
			else
				"${llgo_cmd}" test -c -buildmode="${mode}" \
					-o "${work_dir}/" "${group_imports[@]}"
			fi
		)

		for i in "${!import_paths[@]}"; do
			if [[ "${groups[$i]}" -ne "${group}" ]]; then
				continue
			fi
			stem="${stems[$i]}"
			runner_base="${work_dir}/runner-${i}"
			echo "==> ${test_pkgs[$i]}: run ${mode}"
			runner_cflags=()
			if [[ "${mode}" == c-shared ]]; then
				runner_cflags+=("-DGO_C_SHARED=1")
			fi
			clang -x c -c "${runner_source}" \
				${runner_cflags[@]+"${runner_cflags[@]}"} \
				-o "${runner_base}.o"

			if [[ "${mode}" == c-shared ]]; then
				if [[ "$(uname -s)" == Darwin ]]; then
					library="${work_dir}/lib${stem}.dylib"
				else
					library="${work_dir}/lib${stem}.so"
				fi
				clang "${runner_base}.o" -o "${runner_base}" \
					-L"${work_dir}" "-l${stem}" "-Wl,-rpath,${work_dir}" "${runtime_libs[@]}"
				LD_LIBRARY_PATH="${work_dir}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" \
					DYLD_LIBRARY_PATH="${work_dir}${DYLD_LIBRARY_PATH:+:${DYLD_LIBRARY_PATH}}" \
					"${runner_base}" llgo-cshared-arg-one "llgo c-shared arg two"
			else
				library="${work_dir}/lib${stem}.a"
				clang "${runner_base}.o" -o "${runner_base}" \
					"${library}" "${runtime_libs[@]}"
				"${runner_base}"
			fi

			if [[ ! -s "${library}" ]]; then
				echo "missing ${mode} library: ${library}" >&2
				exit 1
			fi
			for artifact in "${runner_base}" "${runner_base}.o" "${library}" "${work_dir}/lib${stem}.h"; do
				if [[ -e "${artifact}" ]]; then
					unlink "${artifact}"
				fi
			done
		done
	done
done
