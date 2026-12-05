#ifndef LLGO_LTO_PASSES_H
#define LLGO_LTO_PASSES_H

#include "llvm/IR/PassManager.h"

namespace llgo {

inline constexpr char LLGOPreGlobalDCEPassName[] = "llgo-lto-pre-globaldce";
inline constexpr char LLGOInterfaceMethodTypeIDPassName[] =
    "llgo-interface-method-typeids";
inline constexpr char LLGOStringPoolPassName[] = "llgo-string-pool";

void addLLGOInterfaceMethodTypeIDPass(llvm::ModulePassManager &MPM);
void addLLGOReflectMethodByNamePass(llvm::ModulePassManager &MPM);
void addLLGOStringPoolPass(llvm::ModulePassManager &MPM);
void addLLGOLateStringPoolPass(llvm::ModulePassManager &MPM);
void addLLGOTypeIDExportCleanupPass(llvm::ModulePassManager &MPM);

inline void addLLGOPreGlobalDCEPipeline(llvm::ModulePassManager &MPM) {
  addLLGOInterfaceMethodTypeIDPass(MPM);
  addLLGOReflectMethodByNamePass(MPM);
}

} // namespace llgo

#endif // LLGO_LTO_PASSES_H
