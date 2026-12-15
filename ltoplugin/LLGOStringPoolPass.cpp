#include "LLGOLTOPasses.h"

#include "llvm/ADT/SmallPtrSet.h"
#include "llvm/ADT/SmallVector.h"
#include "llvm/ADT/StringRef.h"
#include "llvm/IR/Constants.h"
#include "llvm/IR/GlobalVariable.h"
#include "llvm/IR/Instructions.h"
#include "llvm/IR/IntrinsicInst.h"
#include "llvm/IR/Module.h"
#include "llvm/IR/Operator.h"
#include "llvm/IR/PassManager.h"
#include "llvm/Support/Alignment.h"
#include "llvm/Support/raw_ostream.h"

#include <algorithm>
#include <cstdint>
#include <cstdlib>
#include <map>
#include <optional>
#include <string>
#include <unordered_map>
#include <utility>
#include <vector>

using namespace llvm;

namespace {

static constexpr char LLGOStringPoolEnv[] = "LLGO_LTO_STRING_POOL";
static constexpr uint64_t MaxPooledStringBytes = 65536;
// Suffix array construction uses ~22 bytes per text byte (2B Text + 5x4B SA/rank/count),
// so an 8 MiB per-section text cap bounds peak temporary memory to ~176 MiB.
static constexpr size_t MaxSectionTextBytes = 8u << 20;
static constexpr unsigned MaxCandidateProbes = 64;

bool stringPoolEnabled() {
  const char *Value = std::getenv(LLGOStringPoolEnv);
  if (!Value || Value[0] == '\0')
    return true;
  return StringRef(Value) != "0";
}

// Conservatively computes the alignment required for RootV. Direct reads,
// atomics, memcpy sources, and pointer-forwarding ops are analyzed; any
// unrecognized or escaping use (store of pointer, return, call arg, constant
// initializer, ptrtoint, etc.) preserves the global's declared GVAlign so
// downstream code relying on GVAlign never observes a misaligned address.
uint64_t requiredAlignment(const Value *RootV, uint64_t GVAlign) {
  uint64_t Req = 1;
  uint64_t DepthFallback = std::max<uint64_t>(GVAlign, 16);
  SmallPtrSet<const Value *, 16> Visited;
  SmallVector<std::pair<const Value *, unsigned>, 16> Worklist;
  Worklist.push_back({RootV, 0});
  Visited.insert(RootV);

  while (!Worklist.empty()) {
    auto [V, Depth] = Worklist.pop_back_val();
    if (Depth > 8) {
      Req = std::max(Req, DepthFallback);
      continue;
    }
    for (const Use &U : V->uses()) {
      const User *Usr = U.getUser();
      if (auto *LI = dyn_cast<LoadInst>(Usr)) {
        if (LI->getPointerOperand() == V) {
          Req = std::max<uint64_t>(Req, LI->getAlign().value());
          continue;
        }
      } else if (auto *AR = dyn_cast<AtomicRMWInst>(Usr)) {
        if (AR->getPointerOperand() == V) {
          Req = std::max<uint64_t>(Req, AR->getAlign().value());
          continue;
        }
      } else if (auto *AC = dyn_cast<AtomicCmpXchgInst>(Usr)) {
        if (AC->getPointerOperand() == V) {
          Req = std::max<uint64_t>(Req, AC->getAlign().value());
          continue;
        }
      } else if (auto *MTI = dyn_cast<MemTransferInst>(Usr)) {
        if (MTI->getRawSource() == V) {
          Req = std::max<uint64_t>(Req,
                                   MTI->getSourceAlign().valueOrOne().value());
          continue;
        }
      } else if (isa<ICmpInst>(Usr)) {
        continue;
      } else if (isa<GEPOperator>(Usr) || isa<BitCastOperator>(Usr) ||
                 isa<AddrSpaceCastOperator>(Usr) || isa<SelectInst>(Usr) ||
                 isa<PHINode>(Usr)) {
        if (Visited.insert(Usr).second)
          Worklist.push_back({Usr, Depth + 1});
        continue;
      }

      // Pointer escapes or is used by an unrecognized instruction/constant.
      Req = std::max(Req, GVAlign);
      if (auto *CB = dyn_cast<CallBase>(Usr)) {
        if (CB->isArgOperand(&U)) {
          unsigned ArgNo = CB->getArgOperandNo(&U);
          if (MaybeAlign A = CB->getParamAlign(ArgNo))
            Req = std::max<uint64_t>(Req, A->value());
        }
      }
    }
  }
  return Req;
}

std::optional<std::string>
readPoolableBytes(const GlobalVariable &GV,
                  const SmallPtrSetImpl<const GlobalValue *> &UsedGlobals) {
  if (!GV.isConstant() || !GV.hasInitializer() || GV.isDeclaration() ||
      GV.isThreadLocal() || GV.isExternallyInitialized() || GV.hasComdat() ||
      GV.use_empty())
    return std::nullopt;

  // Only pool module-local globals whose address is insignificant. In full LTO
  // Internalize has already converted non-exported linkonce_odr constants to
  // internal linkage before this late pass runs.
  if (!GV.hasLocalLinkage() || !GV.hasAtLeastLocalUnnamedAddr())
    return std::nullopt;

  if (UsedGlobals.contains(&GV))
    return std::nullopt;

  // Exclude LLVM intrinsics/metadata globals and LLGo's embedded PCLN/funcinfo
  // backing tables (__llgo_funcinfo_* emitted by internal/build/funcinfo_table.go
  // and rewritten/inspected by internal/build/pclntab_embedded.go and
  // internal/pclnpost).
  StringRef Name = GV.getName();
  if (Name.starts_with("llvm.") || Name.starts_with("__llgo_funcinfo_"))
    return std::nullopt;

  auto *ArrayTy = dyn_cast<ArrayType>(GV.getValueType());
  if (!ArrayTy || !ArrayTy->getElementType()->isIntegerTy(8))
    return std::nullopt;

  uint64_t Size = ArrayTy->getNumElements();
  if (Size == 0 || Size > MaxPooledStringBytes)
    return std::nullopt;

  const Constant *Init = GV.getInitializer();
  if (isa<ConstantAggregateZero>(Init))
    return std::string(Size, '\0');

  if (auto *Data = dyn_cast<ConstantDataSequential>(Init)) {
    StringRef Raw = Data->getRawDataValues();
    if (Raw.size() == Size)
      return Raw.str();
    return std::nullopt;
  }

  auto *Array = dyn_cast<ConstantArray>(Init);
  if (!Array || Array->getNumOperands() != Size)
    return std::nullopt;

  std::string Bytes;
  Bytes.reserve(Size);
  for (const Use &Operand : Array->operands()) {
    auto *Byte = dyn_cast<ConstantInt>(Operand.get());
    if (!Byte || Byte->getBitWidth() != 8)
      return std::nullopt;
    Bytes.push_back(static_cast<char>(Byte->getZExtValue()));
  }
  return Bytes;
}

// Builds a suffix array over Text in O(N log N) worst-case time using
// prefix-doubling radix sort. Text elements must be in [1, 257] so that 0 is
// reserved exclusively for out-of-bounds positions.
std::vector<uint32_t> buildSuffixArray(const std::vector<uint16_t> &Text) {
  const size_t N = Text.size();
  std::vector<uint32_t> SA(N), TmpSA(N);
  std::vector<uint32_t> Rank(N), TmpRank(N);
  size_t MaxClass = 258;
  std::vector<uint32_t> Count(std::max(N + 1, MaxClass), 0);

  for (size_t I = 0; I < N; ++I) {
    Rank[I] = Text[I];
    Count[Rank[I]]++;
  }
  for (size_t C = 1; C < MaxClass; ++C)
    Count[C] += Count[C - 1];
  for (size_t I = N; I-- > 0;)
    SA[--Count[Rank[I]]] = static_cast<uint32_t>(I);

  uint32_t Classes = 1;
  TmpRank[SA[0]] = 1;
  for (size_t I = 1; I < N; ++I) {
    if (Rank[SA[I]] != Rank[SA[I - 1]])
      ++Classes;
    TmpRank[SA[I]] = Classes;
  }
  Rank.swap(TmpRank);

  for (size_t Step = 1; Step < N && Classes < N; Step <<= 1) {
    size_t NumBuckets = static_cast<size_t>(Classes) + 1;
    std::fill(Count.begin(), Count.begin() + NumBuckets, 0);
    for (size_t I = 0; I < N; ++I) {
      uint32_t Key2 = (I + Step < N) ? Rank[I + Step] : 0;
      Count[Key2]++;
    }
    for (size_t C = 1; C < NumBuckets; ++C)
      Count[C] += Count[C - 1];
    for (size_t I = N; I-- > 0;) {
      uint32_t Pos = SA[I];
      uint32_t Key2 = (Pos + Step < N) ? Rank[Pos + Step] : 0;
      TmpSA[--Count[Key2]] = Pos;
    }

    std::fill(Count.begin(), Count.begin() + NumBuckets, 0);
    for (size_t I = 0; I < N; ++I)
      Count[Rank[TmpSA[I]]]++;
    for (size_t C = 1; C < NumBuckets; ++C)
      Count[C] += Count[C - 1];
    for (size_t I = N; I-- > 0;) {
      uint32_t Pos = TmpSA[I];
      SA[--Count[Rank[Pos]]] = Pos;
    }

    Classes = 1;
    TmpRank[SA[0]] = 1;
    for (size_t I = 1; I < N; ++I) {
      uint32_t Cur = SA[I];
      uint32_t Prev = SA[I - 1];
      uint32_t Cur2 = (Cur + Step < N) ? Rank[Cur + Step] : 0;
      uint32_t Prev2 = (Prev + Step < N) ? Rank[Prev + Step] : 0;
      if (Rank[Cur] != Rank[Prev] || Cur2 != Prev2)
        ++Classes;
      TmpRank[Cur] = Classes;
    }
    Rank.swap(TmpRank);
  }
  return SA;
}

class LLGOStringPoolPass : public PassInfoMixin<LLGOStringPoolPass> {
public:
  explicit LLGOStringPoolPass(bool RespectEnv = false)
      : RespectEnv(RespectEnv) {}

  PreservedAnalyses run(Module &M, ModuleAnalysisManager &) {
    if (RespectEnv && !stringPoolEnabled())
      return PreservedAnalyses::all();

    SmallVector<GlobalValue *, 32> UsedVec;
    collectUsedGlobalVariables(M, UsedVec, /*CompilerUsed=*/false);
    collectUsedGlobalVariables(M, UsedVec, /*CompilerUsed=*/true);
    SmallPtrSet<const GlobalValue *, 32> UsedGlobals(UsedVec.begin(),
                                                     UsedVec.end());

    struct Entry {
      GlobalVariable *Global;
      std::string Bytes;
      uint64_t GVAlign;
      uint64_t ReqAlign;
      uint32_t Order;
    };

    using SectionKey = std::pair<std::string, unsigned>;
    std::map<SectionKey, SmallVector<Entry, 64>> BySection;
    uint32_t NextOrder = 0;
    for (GlobalVariable &GV : M.globals()) {
      std::optional<std::string> Bytes = readPoolableBytes(GV, UsedGlobals);
      if (!Bytes)
        continue;
      uint64_t GVAlign = GV.getAlign().valueOrOne().value();
      uint64_t ReqAlign = requiredAlignment(&GV, GVAlign);
      BySection[{GV.getSection().str(), GV.getAddressSpace()}].push_back(
          Entry{&GV, std::move(*Bytes), GVAlign, ReqAlign, NextOrder++});
    }
    if (BySection.empty())
      return PreservedAnalyses::all();

    bool Changed = false;
    uint64_t TotalEntries = 0, AbsorbedCount = 0;
    uint64_t TotalInputBytes = 0, AbsorbedBytes = 0;
    uint64_t SkippedSections = 0;

    for (auto &SecPair : BySection) {
      auto &Entries = SecPair.second;
      if (Entries.size() < 2)
        continue;

      // Sort longest first (and higher alignment first on ties) so every
      // strictly longer host entry appears at a smaller index than any entry
      // it can absorb.
      std::sort(Entries.begin(), Entries.end(),
                [](const Entry &A, const Entry &B) {
                  if (A.Bytes.size() != B.Bytes.size())
                    return A.Bytes.size() > B.Bytes.size();
                  if (A.GVAlign != B.GVAlign)
                    return A.GVAlign > B.GVAlign;
                  if (A.Bytes != B.Bytes)
                    return A.Bytes < B.Bytes;
                  return A.Order < B.Order;
                });

      // Step 1: Exact deduplication into unique entries. Trailing NUL bytes in
      // C-string globals are part of Bytes, so exact and substring matches
      // inherently preserve NUL termination.
      struct UniqueEntry {
        GlobalVariable *Global;
        std::string Bytes;
        uint64_t GVAlign;
        uint64_t ReqAlign;
        SmallVector<GlobalVariable *, 2> Duplicates;
      };
      std::vector<UniqueEntry> Unique;
      std::unordered_map<std::string, uint32_t> ExactMap;
      Unique.reserve(Entries.size());

      for (Entry &E : Entries) {
        TotalEntries++;
        TotalInputBytes += E.Bytes.size();
        auto It = ExactMap.find(E.Bytes);
        if (It != ExactMap.end()) {
          UniqueEntry &U = Unique[It->second];
          if (U.GVAlign >= E.ReqAlign) {
            U.ReqAlign = std::max(U.ReqAlign, E.ReqAlign);
            U.Duplicates.push_back(E.Global);
            continue;
          }
        }
        uint32_t Idx = static_cast<uint32_t>(Unique.size());
        ExactMap.try_emplace(E.Bytes, Idx);
        Unique.push_back(
            UniqueEntry{E.Global, std::move(E.Bytes), E.GVAlign, E.ReqAlign, {}});
      }

      // Step 2: Build an O(N log N) suffix array over all unique entries so
      // every arbitrary substring match is found in O(log L) while keeping
      // every surviving root atom separate for linker dead-stripping.
      size_t TotalTextLen = 0;
      for (const UniqueEntry &U : Unique)
        TotalTextLen += U.Bytes.size() + 1;

      std::vector<uint32_t> FinalRoot(Unique.size());
      std::vector<uint64_t> FinalOff(Unique.size(), 0);
      for (uint32_t I = 0; I < Unique.size(); ++I)
        FinalRoot[I] = I;

      if (Unique.size() >= 2 && TotalTextLen > MaxSectionTextBytes) {
        SkippedSections++;
      } else if (Unique.size() >= 2) {
        std::vector<uint16_t> Text;
        std::vector<uint32_t> EntryStart;
        Text.reserve(TotalTextLen);
        EntryStart.reserve(Unique.size() + 1);

        for (uint32_t I = 0; I < Unique.size(); ++I) {
          EntryStart.push_back(static_cast<uint32_t>(Text.size()));
          const std::string &B = Unique[I].Bytes;
          for (unsigned char C : B)
            Text.push_back(static_cast<uint16_t>(C) + 2);
          // Separator 1 sorts strictly below every encoded byte [2..257] so
          // substring queries never match across entry boundaries.
          Text.push_back(1);
        }
        EntryStart.push_back(static_cast<uint32_t>(Text.size()));

        std::vector<uint32_t> SA = buildSuffixArray(Text);
        const size_t N = Text.size();

        auto cmpSuffixToNeedle = [&](uint32_t Pos, StringRef Needle) -> int {
          size_t Len = Needle.size();
          for (size_t K = 0; K < Len; ++K) {
            uint16_t SVal = (Pos + K < N) ? Text[Pos + K] : 0;
            uint16_t NVal = static_cast<uint16_t>(
                static_cast<uint8_t>(Needle[K]) + 2);
            if (SVal != NVal)
              return SVal < NVal ? -1 : 1;
          }
          return 0;
        };

        // Step 3: Process entries longest-to-shortest. Because any strictly
        // longer host has HostIdx < I, FinalRoot[HostIdx] is already resolved
        // to an ultimate surviving root (FinalRoot[R] == R), guaranteeing no
        // absorbed global is ever referenced after erasure.
        for (uint32_t I = 0; I < Unique.size(); ++I) {
          const UniqueEntry &U = Unique[I];
          StringRef Needle(U.Bytes);
          auto It = std::lower_bound(
              SA.begin(), SA.end(), Needle,
              [&](uint32_t Pos, StringRef Val) {
                return cmpSuffixToNeedle(Pos, Val) < 0;
              });
          for (unsigned Probes = 0;
               It != SA.end() && Probes < MaxCandidateProbes; ++It, ++Probes) {
            uint32_t Pos = *It;
            if (cmpSuffixToNeedle(Pos, Needle) != 0)
              break;
            auto EIt = std::upper_bound(EntryStart.begin(), EntryStart.end(), Pos);
            uint32_t HostIdx =
                static_cast<uint32_t>(EIt - EntryStart.begin() - 1);
            uint32_t Off = Pos - EntryStart[HostIdx];
            if (Off >= Unique[HostIdx].Bytes.size() ||
                Unique[HostIdx].Bytes.size() <= U.Bytes.size())
              continue;
            uint32_t RootIdx = FinalRoot[HostIdx];
            uint64_t TotalOff = FinalOff[HostIdx] + Off;
            if (Unique[RootIdx].GVAlign < U.ReqAlign ||
                (TotalOff % U.ReqAlign) != 0)
              continue;
            FinalRoot[I] = RootIdx;
            FinalOff[I] = TotalOff;
            break;
          }
        }
      }

      SmallVector<GlobalVariable *, 64> ToErase;
      for (uint32_t I = 0; I < Unique.size(); ++I) {
        UniqueEntry &U = Unique[I];
        uint32_t RootIdx = FinalRoot[I];
        uint64_t RootOff = FinalOff[I];
        GlobalVariable *RootGV = Unique[RootIdx].Global;

        auto rewriteToRoot = [&](GlobalVariable *GV) {
          Type *IndexTy = M.getDataLayout().getIndexType(RootGV->getType());
          Constant *Replacement = RootGV;
          if (RootOff != 0) {
            Constant *Zero = ConstantInt::get(IndexTy, 0);
            Constant *Off = ConstantInt::get(IndexTy, RootOff);
            SmallVector<Constant *, 2> Indices{Zero, Off};
            Replacement = ConstantExpr::getInBoundsGetElementPtr(
                RootGV->getValueType(), RootGV, Indices);
          }
          GV->replaceAllUsesWith(Replacement);
          ToErase.push_back(GV);
          AbsorbedCount++;
          AbsorbedBytes += U.Bytes.size();
          Changed = true;
        };

        for (GlobalVariable *Dup : U.Duplicates)
          rewriteToRoot(Dup);
        if (RootIdx != I)
          rewriteToRoot(U.Global);
      }

      for (GlobalVariable *GV : ToErase)
        GV->eraseFromParent();
    }

    if ((Changed || SkippedSections > 0) &&
        std::getenv("LLGO_LTO_PLUGIN_VERBOSE")) {
      errs() << "llgo-lto-string-pool: globals=" << TotalEntries
             << " absorbed=" << AbsorbedCount
             << " input-bytes=" << TotalInputBytes
             << " absorbed-bytes=" << AbsorbedBytes
             << " skipped-sections=" << SkippedSections << "\n";
    }
    return Changed ? PreservedAnalyses::none() : PreservedAnalyses::all();
  }

private:
  bool RespectEnv;
};

} // namespace

namespace llgo {

void addLLGOStringPoolPass(ModulePassManager &MPM) {
  MPM.addPass(LLGOStringPoolPass(false));
}

void addLLGOLateStringPoolPass(ModulePassManager &MPM) {
  MPM.addPass(LLGOStringPoolPass(true));
}

} // namespace llgo
