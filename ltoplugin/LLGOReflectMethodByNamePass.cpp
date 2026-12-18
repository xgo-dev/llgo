#include "LLGOLTOPasses.h"

#include "llvm/ADT/DenseMap.h"
#include "llvm/ADT/SmallPtrSet.h"
#include "llvm/ADT/SmallVector.h"
#include "llvm/Analysis/ConstantFolding.h"
#include "llvm/Analysis/ValueTracking.h"
#include "llvm/Config/llvm-config.h"
#include "llvm/IR/Constants.h"
#include "llvm/IR/DataLayout.h"
#include "llvm/IR/Dominators.h"
#include "llvm/IR/IRBuilder.h"
#include "llvm/IR/InstrTypes.h"
#include "llvm/IR/Instructions.h"
#include "llvm/IR/IntrinsicInst.h"
#include "llvm/IR/Intrinsics.h"
#include "llvm/IR/Metadata.h"
#include "llvm/IR/Module.h"
#include "llvm/IR/Operator.h"
#include "llvm/IR/PassManager.h"
#include "llvm/Support/raw_ostream.h"
#include "llvm/Transforms/Utils/GlobalStatus.h"
#include "llvm/Transforms/Utils/ModuleUtils.h"

#include <algorithm>
#include <cstdlib>
#include <optional>
#include <string>

using namespace llvm;

namespace {

static constexpr char ReflectMethodByNameCallAttr[] =
    "llgo.reflect.methodbyname";
static constexpr char ReflectMethodByNameArgAttr[] =
    "llgo.reflect.methodbyname.name";
static constexpr char ReflectMethodByNameValueKind[] = "value";
static constexpr char ReflectMethodByNameTypeKind[] = "type";
static constexpr char ReflectValueMethodTypeID[] = "go.method.value.reflect";
static constexpr char ReflectTypeMethodTypeID[] = "go.method.type.reflect";
static constexpr char ReflectValueMethodTypeIDPrefix[] =
    "go.method.value.reflect.";
static constexpr char ReflectTypeMethodTypeIDPrefix[] =
    "go.method.type.reflect.";
static constexpr char StaticItabSlotMetadata[] = "llgo.static.itab.slot";
static constexpr char RuntimeStringCatSuffix[] =
    "runtime/internal/runtime.StringCat";
static constexpr char RuntimeStringCatBufferSuffix[] =
    "runtime/internal/runtime.StringCatBuffer";
static constexpr char RuntimeStringConcatName[] =
    "github.com/xgo-dev/llgo/runtime/internal/runtime.StringConcat";
static constexpr char RuntimeStringSliceSuffix[] =
    "runtime/internal/runtime.StringSlice";
static constexpr char RuntimeStringSlice2Suffix[] =
    "runtime/internal/runtime.StringSlice2";
static constexpr unsigned MaxReflectMethodNames = 32;
static constexpr unsigned MaxStringAnalysisDepth = 12;
static constexpr unsigned MaxConstantGEPChoices = 32;
static constexpr unsigned MaxReflectFuncAnalysisDepth = 48;

// Keep the replacement bounded. The pass is only meant to refine cases where
// optimization has exposed a small finite set of names. If the set grows too
// large we leave the original generic marker intact, which preserves the old
// conservative GlobalDCE behavior.
bool addName(SmallVectorImpl<std::string> &Names, StringRef Name) {
  for (const std::string &Existing : Names) {
    if (Existing == Name)
      return true;
  }
  if (Names.size() >= MaxReflectMethodNames)
    return false;
  Names.push_back(Name.str());
  return true;
}

// LLGo strings are lowered as (ptr, len). After LTO optimizations the pointer
// usually still points into a private global string literal, possibly with a
// constant GEP offset. Reading through the initializer lets the pass recover
// names that are no longer visible to the Go SSA builder, for example after
// inlining and scalar replacement.
std::optional<std::string> readConstantString(Value *Ptr, Value *Len,
                                              const DataLayout &DL) {
  auto *LenC = dyn_cast<ConstantInt>(Len);
  if (!LenC || LenC->isNegative())
    return std::nullopt;
  uint64_t Size = LenC->getZExtValue();

  int64_t Offset = 0;
  Value *Base = GetPointerBaseWithConstantOffset(Ptr, Offset, DL);
  if (!Base || Offset < 0)
    return std::nullopt;

  auto *GV = dyn_cast<GlobalVariable>(Base->stripPointerCasts());
  if (!GV || !GV->isConstant() || !GV->hasDefinitiveInitializer())
    return std::nullopt;

  auto *Data = dyn_cast<ConstantDataArray>(GV->getInitializer());
  if (!Data || !Data->isString())
    return std::nullopt;

  StringRef Bytes = Data->getAsString();
  uint64_t Start = static_cast<uint64_t>(Offset);
  if (Start > Bytes.size() || Size > Bytes.size() - Start)
    return std::nullopt;
  return Bytes.substr(Start, Size).str();
}

struct MethodNameAnalysis {
  explicit MethodNameAnalysis(const DataLayout &DL) : DL(DL) {}

  const DataLayout &DL;
  DenseMap<GlobalVariable *, bool> ReadOnlyGlobals;

  Constant *foldSnapshotStore(Value *V);
};

bool collectStringSet(Value *Ptr, Value *Len, MethodNameAnalysis &Analysis,
                      SmallVectorImpl<std::string> &Names, unsigned Depth = 0);

bool collectStringSetFromStringValue(Value *StringValue,
                                     MethodNameAnalysis &Analysis,
                                     SmallVectorImpl<std::string> &Names,
                                     unsigned Depth = 0);

bool collectIntegerChoices(Value *V, SmallVectorImpl<uint64_t> &Choices,
                           unsigned Depth = 0);

bool collectStringSetFromFunctionStringArg(Value *Ptr, Value *Len,
                                           MethodNameAnalysis &Analysis,
                                           SmallVectorImpl<std::string> &Names,
                                           unsigned Depth);

std::optional<unsigned> singleExtractValueIndex(ExtractValueInst *Extract) {
  if (!Extract || Extract->getNumIndices() != 1)
    return std::nullopt;
  return Extract->getIndices()[0];
}

std::optional<unsigned> singleInsertValueIndex(InsertValueInst *Insert) {
  if (!Insert || Insert->getNumIndices() != 1)
    return std::nullopt;
  return Insert->getIndices()[0];
}

Value *findInsertedValue(Value *Aggregate, unsigned Index) {
  for (Value *Cur = Aggregate;;) {
    auto *Insert = dyn_cast<InsertValueInst>(Cur);
    if (!Insert)
      return nullptr;
    auto InsertIndex = singleInsertValueIndex(Insert);
    if (InsertIndex && *InsertIndex == Index)
      return Insert->getInsertedValueOperand();
    Cur = Insert->getAggregateOperand();
  }
}

bool collectStringSetFromStringConstant(Constant *C,
                                        MethodNameAnalysis &Analysis,
                                        SmallVectorImpl<std::string> &Names,
                                        unsigned Depth) {
  if (isa<ConstantAggregateZero>(C))
    return addName(Names, "");

  Constant *Ptr = C->getAggregateElement(0U);
  Constant *Len = C->getAggregateElement(1U);
  if (!Ptr || !Len)
    return false;
  return collectStringSet(Ptr, Len, Analysis, Names, Depth + 1);
}

bool addConcatenatedNames(SmallVectorImpl<std::string> &Names,
                          ArrayRef<std::string> Prefixes,
                          ArrayRef<std::string> Suffixes) {
  for (const std::string &Prefix : Prefixes) {
    for (const std::string &Suffix : Suffixes) {
      if (!addName(Names, Prefix + Suffix))
        return false;
    }
  }
  return true;
}

bool isRuntimeStringCat(CallBase *CB) {
  if (!CB)
    return false;
  Function *Callee = CB->getCalledFunction();
  return Callee &&
         (Callee->getName().ends_with(RuntimeStringCatSuffix) ||
          Callee->getName().ends_with(RuntimeStringCatBufferSuffix));
}

unsigned runtimeStringSliceBoundsArgs(CallBase *CB) {
  if (!CB)
    return 0;
  Function *Callee = CB->getCalledFunction();
  if (!Callee)
    return 0;
  // Native signed bounds omit the two signedness flags of the generic entry.
  if (Callee->getName().ends_with(RuntimeStringSliceSuffix))
    return 2;
  return Callee->getName().ends_with(RuntimeStringSlice2Suffix) ? 4 : 0;
}

bool consumeStringCallArgument(CallBase *CB, unsigned &NextArgIndex,
                               MethodNameAnalysis &Analysis,
                               SmallVectorImpl<std::string> &Names,
                               unsigned Depth) {
  if (NextArgIndex >= CB->arg_size())
    return false;

  Value *Arg = CB->getArgOperand(NextArgIndex);
  if (Arg->getType()->isStructTy()) {
    ++NextArgIndex;
    return collectStringSetFromStringValue(Arg, Analysis, Names, Depth + 1);
  }

  if (NextArgIndex + 1 >= CB->arg_size())
    return false;
  Value *Len = CB->getArgOperand(NextArgIndex + 1);
  if (!Arg->getType()->isPointerTy() || !Len->getType()->isIntegerTy())
    return false;
  NextArgIndex += 2;
  return collectStringSet(Arg, Len, Analysis, Names, Depth + 1);
}

bool collectStringSetFromStringCat(CallBase *CB, MethodNameAnalysis &Analysis,
                                   SmallVectorImpl<std::string> &Names,
                                   unsigned Depth) {
  if (!isRuntimeStringCat(CB))
    return false;

  SmallVector<std::string, 4> Prefixes;
  SmallVector<std::string, 4> Suffixes;
  unsigned NextArgIndex = 0;
  // The caller-buffer variant computes the same string, with one trailing
  // storage pointer that does not affect the set of possible method names.
  bool HasBuffer = CB->getCalledFunction()->getName().ends_with(
      RuntimeStringCatBufferSuffix);
  if (!consumeStringCallArgument(CB, NextArgIndex, Analysis, Prefixes, Depth) ||
      !consumeStringCallArgument(CB, NextArgIndex, Analysis, Suffixes, Depth) ||
      NextArgIndex + unsigned(HasBuffer) != CB->arg_size() ||
      (HasBuffer && !CB->getArgOperand(NextArgIndex)->getType()->isPointerTy()))
    return false;
  return addConcatenatedNames(Names, Prefixes, Suffixes);
}

bool collectStringSetFromStringSlice(CallBase *CB, MethodNameAnalysis &Analysis,
                                     SmallVectorImpl<std::string> &Names,
                                     unsigned Depth) {
  unsigned BoundsArgs = runtimeStringSliceBoundsArgs(CB);
  if (!BoundsArgs)
    return false;

  SmallVector<std::string, 4> Bases;
  unsigned NextArgIndex = 0;
  if (!consumeStringCallArgument(CB, NextArgIndex, Analysis, Bases, Depth) ||
      CB->arg_size() != NextArgIndex + BoundsArgs)
    return false;

  SmallVector<uint64_t, 4> Lows;
  SmallVector<uint64_t, 4> Highs;
  if (!collectIntegerChoices(CB->getArgOperand(NextArgIndex), Lows,
                             Depth + 1) ||
      !collectIntegerChoices(CB->getArgOperand(NextArgIndex + 1), Highs,
                             Depth + 1))
    return false;

  for (const std::string &Base : Bases) {
    for (uint64_t I : Lows) {
      for (uint64_t J : Highs) {
        if (I > J || J > Base.size())
          return false;
        if (!addName(Names, StringRef(Base).substr(I, J - I)))
          return false;
      }
    }
  }
  return true;
}

bool hasOnlyReadUses(User *U, SmallPtrSetImpl<User *> &Seen,
                     bool FollowGlobalPointerLoads = false) {
  if (!Seen.insert(U).second)
    return true;

  if (auto *Load = dyn_cast<LoadInst>(U)) {
    if (!Load->isSimple())
      return false;
    if (!FollowGlobalPointerLoads || !Load->getType()->isPointerTy() ||
        !isa<GlobalVariable>(
            Load->getPointerOperand()->stripPointerCasts()))
      return true;
    for (User *Next : Load->users()) {
      if (!hasOnlyReadUses(Next, Seen, false))
        return false;
    }
    return true;
  }

  // A static slice backing array is referenced by the constant slice-header
  // initializer, which in turn initializes the package global. Follow that
  // chain and prove that pointers loaded from the slice header are only used
  // for reads before consulting the backing initializer.
  if (isa<ConstantAggregate>(U) || isa<GlobalVariable>(U)) {
    for (User *Next : U->users()) {
      if (!hasOnlyReadUses(Next, Seen, true))
        return false;
    }
    return true;
  }

  if (isa<GEPOperator>(U) || isa<BitCastOperator>(U) ||
      isa<AddrSpaceCastOperator>(U) || isa<BitCastInst>(U) ||
      isa<AddrSpaceCastInst>(U)) {
    for (User *Next : U->users()) {
      if (!hasOnlyReadUses(Next, Seen, FollowGlobalPointerLoads))
        return false;
    }
    return true;
  }

  return false;
}

bool canReadGlobalInitializer(GlobalVariable *GV) {
  if (!GV || !GV->hasInitializer() || GV->isExternallyInitialized())
    return false;
  if (GV->isConstant())
    return true;

  // LLGo can emit pure package literals as mutable globals with initializers.
  // After full LTO, if every remaining use is a simple load through
  // value-preserving pointer operations, the initializer is the only value this
  // pass can observe.
  SmallPtrSet<User *, 16> Seen;
  for (User *U : GV->users()) {
    if (!hasOnlyReadUses(U, Seen))
      return false;
  }
  return true;
}

Constant *constantAtByteOffset(Constant *Init, uint64_t Offset, Type *LoadTy,
                               const DataLayout &DL) {
  if (!Init)
    return nullptr;
  if (Offset == 0 && Init->getType() == LoadTy)
    return Init;

  if (isa<ConstantAggregateZero>(Init)) {
    uint64_t LoadSize = DL.getTypeStoreSize(LoadTy);
    uint64_t InitSize = DL.getTypeAllocSize(Init->getType());
    if (Offset <= InitSize && LoadSize <= InitSize - Offset)
      return Constant::getNullValue(LoadTy);
    return nullptr;
  }

  Type *Ty = Init->getType();
  if (auto *StructTy = dyn_cast<StructType>(Ty)) {
    if (!StructTy->isSized())
      return nullptr;
    const StructLayout *Layout = DL.getStructLayout(StructTy);
    if (Offset >= Layout->getSizeInBytes())
      return nullptr;
    unsigned Index = Layout->getElementContainingOffset(Offset);
    uint64_t ElemOffset = Layout->getElementOffset(Index);
    Constant *Elem = Init->getAggregateElement(Index);
    if (!Elem)
      return nullptr;
    return constantAtByteOffset(Elem, Offset - ElemOffset, LoadTy, DL);
  }

  if (auto *ArrayTy = dyn_cast<ArrayType>(Ty)) {
    Type *ElemTy = ArrayTy->getElementType();
    uint64_t ElemSize = DL.getTypeAllocSize(ElemTy);
    if (ElemSize == 0)
      return nullptr;
    uint64_t Index = Offset / ElemSize;
    if (Index >= ArrayTy->getNumElements())
      return nullptr;
    Constant *Elem = Init->getAggregateElement(static_cast<unsigned>(Index));
    if (!Elem)
      return nullptr;
    return constantAtByteOffset(Elem, Offset - Index * ElemSize, LoadTy, DL);
  }

  return nullptr;
}

Constant *foldLoadFromConstantPtr(Constant *Ptr, Type *LoadTy,
                                  const DataLayout &DL) {
  if (Constant *Folded = ConstantFoldLoadFromConstPtr(Ptr, LoadTy, DL))
    return Folded;

  int64_t Offset = 0;
  Value *Base = GetPointerBaseWithConstantOffset(Ptr, Offset, DL);
  if (!Base || Offset < 0)
    return nullptr;
  auto *GV = dyn_cast<GlobalVariable>(Base->stripPointerCasts());
  if (!canReadGlobalInitializer(GV))
    return nullptr;
  return constantAtByteOffset(GV->getInitializer(),
                              static_cast<uint64_t>(Offset), LoadTy, DL);
}

Constant *foldConstantLoad(LoadInst *Load, const DataLayout &DL) {
  if (!Load || !Load->isSimple())
    return nullptr;
  auto *Ptr =
      dyn_cast<Constant>(Load->getPointerOperand()->stripPointerCasts());
  if (!Ptr)
    return nullptr;
  return foldLoadFromConstantPtr(Ptr, Load->getType(), DL);
}

bool addIntegerChoice(SmallVectorImpl<uint64_t> &Choices, uint64_t Value) {
  for (uint64_t Existing : Choices) {
    if (Existing == Value)
      return true;
  }
  if (Choices.size() >= MaxConstantGEPChoices)
    return false;
  Choices.push_back(Value);
  return true;
}

bool collectIntegerChoices(Value *V, SmallVectorImpl<uint64_t> &Choices,
                           unsigned Depth) {
  if (Depth > MaxStringAnalysisDepth)
    return false;

  if (auto *C = dyn_cast<ConstantInt>(V)) {
    if (C->isNegative())
      return false;
    return addIntegerChoice(Choices, C->getZExtValue());
  }

  if (auto *ZExt = dyn_cast<ZExtInst>(V)) {
    if (ZExt->getSrcTy()->isIntegerTy(1))
      return addIntegerChoice(Choices, 0) && addIntegerChoice(Choices, 1);
  }

  if (auto *Sel = dyn_cast<SelectInst>(V)) {
    return collectIntegerChoices(Sel->getTrueValue(), Choices, Depth + 1) &&
           collectIntegerChoices(Sel->getFalseValue(), Choices, Depth + 1);
  }

  if (auto *Phi = dyn_cast<PHINode>(V)) {
    for (Value *Incoming : Phi->incoming_values()) {
      if (!collectIntegerChoices(Incoming, Choices, Depth + 1))
        return false;
    }
    return true;
  }

  return false;
}

bool isSelfIncrementingPhi(Value *V, unsigned Depth = 0);

std::optional<int64_t> signedConstantInt(Value *V) {
  auto *C = dyn_cast<ConstantInt>(V);
  if (!C || C->getBitWidth() > 64)
    return std::nullopt;
  return C->getSExtValue();
}

bool isAddOfPhi(Value *V, PHINode *Phi, int64_t &Step, unsigned Depth) {
  if (Depth > MaxStringAnalysisDepth)
    return false;

  if (auto *Cast = dyn_cast<CastInst>(V)) {
    if (Cast->getType()->isIntegerTy() &&
        Cast->getOperand(0)->getType()->isIntegerTy())
      return isAddOfPhi(Cast->getOperand(0), Phi, Step, Depth + 1);
  }

  auto *Bin = dyn_cast<BinaryOperator>(V);
  if (!Bin || Bin->getOpcode() != Instruction::Add)
    return false;

  Value *LHS = Bin->getOperand(0);
  Value *RHS = Bin->getOperand(1);
  if (LHS == Phi) {
    if (auto C = signedConstantInt(RHS)) {
      Step = *C;
      return true;
    }
  }
  if (RHS == Phi) {
    if (auto C = signedConstantInt(LHS)) {
      Step = *C;
      return true;
    }
  }
  return false;
}

bool isIncrementOfPhi(Value *V, PHINode *Phi, unsigned Depth) {
  int64_t Step = 0;
  return isAddOfPhi(V, Phi, Step, Depth);
}

bool isSelfIncrementingPhi(Value *V, unsigned Depth) {
  if (Depth > MaxStringAnalysisDepth)
    return false;

  if (auto *Cast = dyn_cast<CastInst>(V)) {
    if (Cast->getType()->isIntegerTy() &&
        Cast->getOperand(0)->getType()->isIntegerTy())
      return isSelfIncrementingPhi(Cast->getOperand(0), Depth + 1);
  }

  auto *Phi = dyn_cast<PHINode>(V);
  if (!Phi)
    return false;

  bool HasSeed = false;
  bool HasStep = false;
  for (Value *Incoming : Phi->incoming_values()) {
    if (auto *C = dyn_cast<ConstantInt>(Incoming)) {
      if (C->isNegative())
        return false;
      HasSeed = true;
      continue;
    }
    if (isIncrementOfPhi(Incoming, Phi, Depth + 1)) {
      HasStep = true;
      continue;
    }
  }
  return HasSeed && HasStep;
}

bool isNormalizedInductionIndex(Value *V, unsigned Depth = 0) {
  if (isSelfIncrementingPhi(V, Depth))
    return true;
  if (Depth > MaxStringAnalysisDepth)
    return false;

  auto *Bin = dyn_cast<BinaryOperator>(V);
  if (!Bin || Bin->getOpcode() != Instruction::Add)
    return false;

  PHINode *Phi = nullptr;
  int64_t Adjustment = 0;
  if ((Phi = dyn_cast<PHINode>(Bin->getOperand(0)))) {
    auto C = signedConstantInt(Bin->getOperand(1));
    if (!C)
      return false;
    Adjustment = *C;
  } else if ((Phi = dyn_cast<PHINode>(Bin->getOperand(1)))) {
    auto C = signedConstantInt(Bin->getOperand(0));
    if (!C)
      return false;
    Adjustment = *C;
  } else {
    return false;
  }

  bool HasSeed = false;
  bool HasStep = false;
  for (Value *Incoming : Phi->incoming_values()) {
    if (auto Seed = signedConstantInt(Incoming)) {
      if (*Seed + Adjustment != 0)
        return false;
      HasSeed = true;
      continue;
    }

    int64_t Step = 0;
    if (isAddOfPhi(Incoming, Phi, Step, Depth + 1) && Step == 1) {
      HasStep = true;
      continue;
    }
    return false;
  }
  return HasSeed && HasStep;
}

bool collectBoundedInductionChoices(Value *Index, uint64_t Bound,
                                    SmallVectorImpl<uint64_t> &Choices) {
  if (Bound > MaxConstantGEPChoices || !isNormalizedInductionIndex(Index))
    return false;
  for (uint64_t I = 0; I != Bound; ++I) {
    if (!addIntegerChoice(Choices, I))
      return false;
  }
  return true;
}

bool collectIndexConstants(Value *Index, SmallVectorImpl<Constant *> &Constants,
                           std::optional<uint64_t> Bound = std::nullopt) {
  if (auto *C = dyn_cast<ConstantInt>(Index)) {
    if (Bound && C->getZExtValue() >= *Bound)
      return false;
    Constants.push_back(C);
    return true;
  }

  SmallVector<uint64_t, 4> Choices;
  if (!collectIntegerChoices(Index, Choices)) {
    if (!Bound || !collectBoundedInductionChoices(Index, *Bound, Choices))
      return false;
  }

  Type *IndexTy = Index->getType();
  for (uint64_t Choice : Choices) {
    if (Bound && Choice >= *Bound)
      return false;
    Constants.push_back(ConstantInt::get(IndexTy, Choice));
  }
  return true;
}

// LLVM 23 canonicalizes aggregate GEP element types to byte arrays. Only
// the allocation stride matters for enumerating elements of the underlying
// array; requiring identical IR types would lose the proven finite bound.
bool hasSameFixedAllocationSize(Type *A, Type *B, const DataLayout &DL) {
  if (!A->isSized() || !B->isSized())
    return false;
  TypeSize ASize = DL.getTypeAllocSize(A);
  TypeSize BSize = DL.getTypeAllocSize(B);
  return !ASize.isScalable() && !BSize.isScalable() && ASize == BSize;
}

std::optional<uint64_t>
firstIndexArrayBound(ArrayRef<Constant *> Bases, Type *ElemTy,
                     const DataLayout &DL) {
  std::optional<uint64_t> Bound;
  for (Constant *Base : Bases) {
    int64_t Offset = 0;
    Value *Root = GetPointerBaseWithConstantOffset(Base, Offset, DL);
    auto *GV = Root ? dyn_cast<GlobalVariable>(Root->stripPointerCasts())
                    : nullptr;
    auto *ArrayTy = GV ? dyn_cast<ArrayType>(GV->getValueType()) : nullptr;
    if (!ArrayTy || Offset != 0 ||
        !hasSameFixedAllocationSize(ArrayTy->getElementType(), ElemTy, DL))
      return std::nullopt;
    uint64_t Current = ArrayTy->getNumElements();
    if (Bound && *Bound != Current)
      return std::nullopt;
    Bound = Current;
  }
  return Bound;
}

bool enumerateConstantPointers(Value *Ptr, const DataLayout &DL,
                               SmallVectorImpl<Constant *> &Pointers) {
  Ptr = Ptr->stripPointerCasts();
  if (auto *C = dyn_cast<Constant>(Ptr)) {
    Pointers.push_back(C);
    return true;
  }

  if (auto *Load = dyn_cast<LoadInst>(Ptr)) {
    Constant *Folded = foldConstantLoad(Load, DL);
    return Folded && enumerateConstantPointers(Folded, DL, Pointers);
  }

  auto *GEP = dyn_cast<GEPOperator>(Ptr);
  if (!GEP)
    return false;

  SmallVector<Constant *, 4> Bases;
  if (!enumerateConstantPointers(GEP->getPointerOperand(), DL, Bases))
    return false;

  SmallVector<SmallVector<Constant *, 4>, 4> IndexChoices;
  Type *IndexedTy = GEP->getSourceElementType();
  bool FirstIndex = true;
  for (Value *Index : GEP->indices()) {
    SmallVector<Constant *, 4> Choices;
    std::optional<uint64_t> Bound;
    if (FirstIndex) {
      Bound = firstIndexArrayBound(Bases, IndexedTy, DL);
    } else {
      if (auto *ArrayTy = dyn_cast<ArrayType>(IndexedTy))
        Bound = ArrayTy->getNumElements();
    }
    if (!collectIndexConstants(Index, Choices, Bound))
      return false;
    IndexChoices.push_back(std::move(Choices));

    if (FirstIndex) {
      FirstIndex = false;
      continue;
    }
    if (auto *StructTy = dyn_cast<StructType>(IndexedTy)) {
      auto *C = dyn_cast<ConstantInt>(Index);
      if (!C || C->getZExtValue() >= StructTy->getNumElements())
        return false;
      IndexedTy =
          StructTy->getElementType(static_cast<unsigned>(C->getZExtValue()));
    } else if (auto *ArrayTy = dyn_cast<ArrayType>(IndexedTy)) {
      IndexedTy = ArrayTy->getElementType();
    }
  }

  SmallVector<SmallVector<Constant *, 4>, 8> Work;
  Work.push_back({});
  for (ArrayRef<Constant *> Choices : IndexChoices) {
    SmallVector<SmallVector<Constant *, 4>, 8> Next;
    for (const auto &Prefix : Work) {
      for (Constant *Choice : Choices) {
        if (Next.size() >= MaxConstantGEPChoices)
          return false;
        SmallVector<Constant *, 4> Combined(Prefix.begin(), Prefix.end());
        Combined.push_back(Choice);
        Next.push_back(std::move(Combined));
      }
    }
    Work = std::move(Next);
  }

  for (Constant *Base : Bases) {
    for (const auto &Indices : Work) {
      if (Pointers.size() >= MaxConstantGEPChoices)
        return false;
      Pointers.push_back(ConstantExpr::getGetElementPtr(
          GEP->getSourceElementType(), Base, Indices, GEP->isInBounds()));
    }
  }
  return true;
}

struct LocalStringSlot {
  AllocaInst *Base;
  uint64_t Offset;
};

bool enumerateLocalStringSlots(Value *Ptr, const DataLayout &DL,
                               SmallVectorImpl<LocalStringSlot> &Slots) {
  Ptr = Ptr->stripPointerCasts();
  // SROA can turn a snapshot's indexed access into a phi of fixed slots.
  if (auto *Phi = dyn_cast<PHINode>(Ptr)) {
    if (Phi->getNumIncomingValues() > MaxConstantGEPChoices)
      return false;
    for (Value *Incoming : Phi->incoming_values()) {
      int64_t Offset = 0;
      auto *Base = dyn_cast<AllocaInst>(
          GetPointerBaseWithConstantOffset(Incoming, Offset, DL));
      if (!Base || Base->isArrayAllocation() || Offset < 0 ||
          (!Slots.empty() && Slots.front().Base != Base))
        return false;
      auto *ArrayTy = dyn_cast<ArrayType>(Base->getAllocatedType());
      if (!ArrayTy)
        return false;
      TypeSize Stride = DL.getTypeAllocSize(ArrayTy->getElementType());
      if (Stride.isScalable() || Stride.isZero())
        return false;
      uint64_t ElemSize = Stride.getFixedValue();
      auto SlotOffset = static_cast<uint64_t>(Offset);
      if (SlotOffset % ElemSize != 0 ||
          SlotOffset / ElemSize >= ArrayTy->getNumElements())
        return false;
      Slots.push_back({Base, SlotOffset});
    }
    return !Slots.empty();
  }

  auto *GEP = dyn_cast<GEPOperator>(Ptr);
  if (!GEP || GEP->getNumIndices() != 1)
    return false;

  auto *Base =
      dyn_cast<AllocaInst>(GEP->getPointerOperand()->stripPointerCasts());
  if (!Base || Base->isArrayAllocation())
    return false;

  auto *ArrayTy = dyn_cast<ArrayType>(Base->getAllocatedType());
  if (!ArrayTy ||
      !hasSameFixedAllocationSize(ArrayTy->getElementType(),
                                  GEP->getSourceElementType(), DL))
    return false;

  SmallVector<Constant *, 4> Indices;
  if (!collectIndexConstants(*GEP->idx_begin(), Indices,
                             ArrayTy->getNumElements()))
    return false;

  uint64_t ElemSize = DL.getTypeAllocSize(ArrayTy->getElementType());
  for (Constant *Index : Indices) {
    auto *IndexC = dyn_cast<ConstantInt>(Index);
    if (!IndexC || IndexC->isNegative())
      return false;
    Slots.push_back({Base, IndexC->getZExtValue() * ElemSize});
  }
  return true;
}

// Follow a snapshot store back to its source only if the global is proven
// read-only. A mutable source must keep the generic reflection check.
Constant *MethodNameAnalysis::foldSnapshotStore(Value *V) {
  if (auto *C = dyn_cast<Constant>(V))
    return C;
  auto *Load = dyn_cast<LoadInst>(V);
  if (!Load || !Load->isSimple())
    return nullptr;
  int64_t Offset = 0;
  auto *Global = dyn_cast<GlobalVariable>(
      GetPointerBaseWithConstantOffset(Load->getPointerOperand(), Offset, DL));
  if (!Global || !Global->hasLocalLinkage() ||
      !Global->hasDefinitiveInitializer() || Offset < 0)
    return nullptr;
  if (!Global->isConstant()) {
    // A pointer stored in another global may escape through a field or an
    // aggregate load. Prove immutability once for all snapshots in the module.
    auto [It, Inserted] = ReadOnlyGlobals.try_emplace(Global, false);
    if (Inserted) {
      GlobalStatus Status;
      It->second = !GlobalStatus::analyzeGlobal(Global, Status) &&
                   Status.StoredType == GlobalStatus::NotStored;
    }
    if (!It->second)
      return nullptr;
  }
  Constant *Init = Global->getInitializer();
  Type *Ty = Load->getType();
  if (Constant *C = constantAtByteOffset(Init, Offset, Ty, DL))
    return C;
  return ConstantFoldLoadFromConst(
      Init, Ty, APInt(DL.getIndexSizeInBits(Global->getAddressSpace()), Offset),
      DL);
}

bool hasOnlyConstantLocalSlotUses(Value *Ptr, AllocaInst *Base,
                                  MethodNameAnalysis &Analysis,
                                  SmallPtrSetImpl<User *> &Seen) {
  for (User *U : Ptr->users()) {
    if (!Seen.insert(U).second)
      continue;

    if (auto *Load = dyn_cast<LoadInst>(U)) {
      if (!Load->isSimple())
        return false;
      continue;
    }

    if (auto *Store = dyn_cast<StoreInst>(U)) {
      if (!Store->isSimple() ||
          !Analysis.foldSnapshotStore(Store->getValueOperand()))
        return false;
      int64_t Offset = 0;
      Value *FoundBase = GetPointerBaseWithConstantOffset(
          Store->getPointerOperand(), Offset, Analysis.DL);
      if (FoundBase != Base || Offset < 0)
        return false;
      continue;
    }

    if (isa<PHINode>(U) || isa<GEPOperator>(U) || isa<BitCastOperator>(U) ||
        isa<AddrSpaceCastOperator>(U) || isa<BitCastInst>(U) ||
        isa<AddrSpaceCastInst>(U)) {
      if (!hasOnlyConstantLocalSlotUses(U, Base, Analysis, Seen))
        return false;
      continue;
    }

    auto *II = dyn_cast<IntrinsicInst>(U);
    if (II && (II->getIntrinsicID() == Intrinsic::lifetime_start ||
               II->getIntrinsicID() == Intrinsic::lifetime_end))
      continue;
    return false;
  }
  return true;
}

Constant *findDominatingLocalConstant(AllocaInst *Base, uint64_t WantOffset,
                                      LoadInst *Load,
                                      MethodNameAnalysis &Analysis,
                                      DominatorTree &DT) {
  uint64_t LoadSize = Analysis.DL.getTypeStoreSize(Load->getType());
  Constant *Found = nullptr;
  for (BasicBlock &BB : *Base->getFunction()) {
    for (Instruction &I : BB) {
      auto *Store = dyn_cast<StoreInst>(&I);
      if (!Store)
        continue;

      int64_t Offset = 0;
      Value *FoundBase = GetPointerBaseWithConstantOffset(
          Store->getPointerOperand(), Offset, Analysis.DL);
      if (FoundBase != Base || Offset < 0)
        continue;

      uint64_t StoreOffset = static_cast<uint64_t>(Offset);
      uint64_t StoreSize =
          Analysis.DL.getTypeStoreSize(Store->getValueOperand()->getType());
      if (StoreOffset + StoreSize <= WantOffset ||
          WantOffset + LoadSize <= StoreOffset)
        continue;

      auto *C = Analysis.foldSnapshotStore(Store->getValueOperand());
      if (!Store->isSimple() || StoreOffset != WantOffset ||
          Store->getValueOperand()->getType() != Load->getType() || !C ||
          !DT.dominates(Store, Load) || (Found && Found != C))
        return nullptr;
      Found = C;
    }
  }
  return Found;
}

bool isByteOffsetFrom(Value *Ptr, Value *Base, int64_t WantOffset,
                      const DataLayout &DL) {
  int64_t Offset = 0;
  Value *FoundBase = GetPointerBaseWithConstantOffset(Ptr, Offset, DL);
  return FoundBase == Base->stripPointerCasts() && Offset == WantOffset;
}

Constant *byteOffsetPointer(Constant *Base, uint64_t Offset, LLVMContext &Ctx) {
  Type *Int8Ty = Type::getInt8Ty(Ctx);
  Type *Int64Ty = Type::getInt64Ty(Ctx);
  Constant *Index = ConstantInt::get(Int64Ty, Offset);
  return ConstantExpr::getGetElementPtr(Int8Ty, Base,
                                        ArrayRef<Constant *>{Index});
}

bool collectStringSetFromConstantSlots(LoadInst *PtrLoad, LoadInst *LenLoad,
                                       MethodNameAnalysis &Analysis,
                                       SmallVectorImpl<std::string> &Names,
                                       unsigned Depth) {
  if (!PtrLoad || !LenLoad || !PtrLoad->isSimple() || !LenLoad->isSimple())
    return false;

  Value *StringSlot = PtrLoad->getPointerOperand()->stripPointerCasts();
  if (!isByteOffsetFrom(LenLoad->getPointerOperand(), StringSlot, 8,
                        Analysis.DL))
    return false;

  SmallVector<Constant *, 4> Slots;
  if (!enumerateConstantPointers(StringSlot, Analysis.DL, Slots))
    return false;

  LLVMContext &Ctx = PtrLoad->getContext();
  for (Constant *Slot : Slots) {
    Constant *Ptr =
        foldLoadFromConstantPtr(Slot, PtrLoad->getType(), Analysis.DL);
    Constant *LenPtr = byteOffsetPointer(Slot, 8, Ctx);
    Constant *Len =
        foldLoadFromConstantPtr(LenPtr, LenLoad->getType(), Analysis.DL);
    if (!Ptr || !Len || !collectStringSet(Ptr, Len, Analysis, Names, Depth + 1))
      return false;
  }
  return true;
}

bool collectStringSetFromLocalSlots(LoadInst *PtrLoad, LoadInst *LenLoad,
                                    MethodNameAnalysis &Analysis,
                                    SmallVectorImpl<std::string> &Names,
                                    unsigned Depth) {
  if (!PtrLoad || !LenLoad || !PtrLoad->isSimple() || !LenLoad->isSimple())
    return false;

  Value *StringSlot = PtrLoad->getPointerOperand()->stripPointerCasts();
  if (!isByteOffsetFrom(LenLoad->getPointerOperand(), StringSlot, 8,
                        Analysis.DL))
    return false;

  SmallVector<LocalStringSlot, 4> Slots;
  if (!enumerateLocalStringSlots(StringSlot, Analysis.DL, Slots) ||
      Slots.empty())
    return false;

  AllocaInst *Base = Slots.front().Base;
  SmallPtrSet<User *, 16> Seen;
  if (!hasOnlyConstantLocalSlotUses(Base, Base, Analysis, Seen))
    return false;

  DominatorTree DT(*Base->getFunction());
  for (const LocalStringSlot &Slot : Slots) {
    if (Slot.Base != Base)
      return false;
    Constant *Ptr =
        findDominatingLocalConstant(Base, Slot.Offset, PtrLoad, Analysis, DT);
    Constant *Len = findDominatingLocalConstant(Base, Slot.Offset + 8, LenLoad,
                                                Analysis, DT);
    if (!Ptr || !Len || !collectStringSet(Ptr, Len, Analysis, Names, Depth + 1))
      return false;
  }
  return true;
}

struct ConcatSlot {
  Value *StringOrPointer = nullptr;
  Value *Length = nullptr;
};

// Audit every use and record each whole String or exact field store once.
// The reader checks the complete representation after all stores are known.
bool collectStringConcatSlots(AllocaInst *Base, StructType *ElemTy,
                              CallBase *At, const DataLayout &DL,
                              MutableArrayRef<ConcatSlot> Slots) {
  uint64_t TableSize = DL.getTypeAllocSize(Base->getAllocatedType());
  uint64_t ElemSize = DL.getTypeAllocSize(ElemTy);
  uint64_t LenOffset = DL.getStructLayout(ElemTy)->getElementOffset(1);
  SmallVector<Value *, 16> Work{Base};
  SmallPtrSet<Value *, 32> Seen;
  SmallVector<StoreInst *, 16> Stores;
  MemSetInst *Initializer = nullptr;
  while (!Work.empty()) {
    Value *V = Work.pop_back_val();
    if (!Seen.insert(V).second)
      continue;
    for (Use &Operand : V->uses()) {
      User *U = Operand.getUser();
      // Unknown bundles can capture pointers and affect memory before/after
      // the callee. Checking the callee alone does not prove this use safe.
      if (auto *Call = dyn_cast<CallBase>(U); Call && Call->hasOperandBundles())
        return false;
      if (auto *Store = dyn_cast<StoreInst>(U)) {
        int64_t Offset = 0;
        Value *StoreBase = GetPointerBaseWithConstantOffset(
            Store->getPointerOperand(), Offset, DL);
        Value *Stored = Store->getValueOperand();
        if (!Store->isSimple() ||
            Operand.getOperandNo() != StoreInst::getPointerOperandIndex() ||
            StoreBase != Base || Offset < 0 ||
            static_cast<uint64_t>(Offset) >= TableSize)
          return false;
        auto &Slot = Slots[static_cast<uint64_t>(Offset) / ElemSize];
        uint64_t FieldOffset = static_cast<uint64_t>(Offset) % ElemSize;
        Type *Ty = Stored->getType();
        if (FieldOffset == 0) {
          if (Ty != ElemTy && Ty != ElemTy->getElementType(0))
            return false;
        } else if (FieldOffset != LenOffset || Ty != ElemTy->getElementType(1)) {
          return false;
        }
        Value *&RecordedValue =
            FieldOffset == 0 ? Slot.StringOrPointer : Slot.Length;
        if (RecordedValue)
          return false;
        RecordedValue = Stored;
        Stores.push_back(Store);
        continue;
      }
      if (isa<GEPOperator>(U) || isa<BitCastOperator>(U) ||
          isa<AddrSpaceCastOperator>(U)) {
        Work.push_back(U);
        continue;
      }
      if (auto *Set = dyn_cast<MemSetInst>(U)) {
        auto *Byte = dyn_cast<ConstantInt>(Set->getValue());
        auto *Size = dyn_cast<ConstantInt>(Set->getLength());
        if (&Operand != &Set->getRawDestUse() || Initializer ||
            Set->isVolatile() || !Byte || !Byte->isZero() || !Size ||
            Size->getValue() != TableSize ||
            !isByteOffsetFrom(Set->getDest(), Base, 0, DL))
          return false;
        Initializer = Set;
        continue;
      }
      if (auto *Lifetime = dyn_cast<LifetimeIntrinsic>(U);
          Lifetime && &Operand == &Lifetime->getArgOperandUse(0))
        continue;
      // Only the data argument borrows the table. Other arguments or ABI
      // forms must not inherit that guarantee from the callee's identity.
      if (U == At && &Operand == &At->getArgOperandUse(0))
        continue;
      return false;
    }
  }
  DominatorTree DT(*Base->getFunction());
  for (StoreInst *Store : Stores) {
    if (!DT.dominates(Store, At) ||
        (Initializer && !DT.dominates(Initializer, Store)))
      return false;
  }
  return true;
}

// The compiler passes the start of one fixed array and its exact element count.
// Recover only that shape; unknown aliases or writes keep reflection generic.
bool collectStringSetFromStringConcat(CallBase *CB,
                                      MethodNameAnalysis &Analysis,
                                      SmallVectorImpl<std::string> &Names,
                                      unsigned Depth) {
  Function *Callee = CB ? CB->getCalledFunction() : nullptr;
  if (!Callee || Callee->getName() != RuntimeStringConcatName ||
      CB->arg_size() != 3 ||
      !CB->getArgOperand(0)->getType()->isPointerTy() ||
      !CB->getArgOperand(2)->getType()->isPointerTy())
    return false;
  auto *Count = dyn_cast<ConstantInt>(CB->getArgOperand(1));
  if (!Count || (Count->getBitWidth() != 32 && Count->getBitWidth() != 64) ||
      Count->getBitWidth() != Analysis.DL.getPointerSizeInBits() ||
      Count->isNegative() || Count->isZero() ||
      Count->getZExtValue() > MaxConstantGEPChoices)
    return false;
  auto *Base = dyn_cast<AllocaInst>(CB->getArgOperand(0)->stripPointerCasts());
  if (!Base || Base->isArrayAllocation())
    return false;
  auto *ArrayTy = dyn_cast<ArrayType>(Base->getAllocatedType());
  if (!ArrayTy || ArrayTy->getNumElements() != Count->getZExtValue())
    return false;
  auto *ElemTy = dyn_cast<StructType>(ArrayTy->getElementType());
  if (!ElemTy || ElemTy->getNumElements() != 2 ||
      ElemTy->getElementType(0) != CB->getArgOperand(0)->getType() ||
      ElemTy->getElementType(1) != CB->getArgOperand(1)->getType())
    return false;

  SmallVector<ConcatSlot, 16> Slots(ArrayTy->getNumElements());
  if (!collectStringConcatSlots(Base, ElemTy, CB, Analysis.DL, Slots))
    return false;

  SmallVector<std::string, 4> Prefixes;
  Prefixes.push_back("");
  for (const ConcatSlot &Slot : Slots) {
    if (!Slot.StringOrPointer)
      return false;
    SmallVector<std::string, 4> Parts;
    if (Slot.StringOrPointer->getType() == ElemTy) {
      if (Slot.Length || !collectStringSetFromStringValue(
                             Slot.StringOrPointer, Analysis, Parts, Depth + 1))
        return false;
    } else if (!Slot.Length ||
               !collectStringSet(Slot.StringOrPointer, Slot.Length, Analysis,
                                 Parts, Depth + 1)) {
      return false;
    }
    SmallVector<std::string, 4> Combined;
    if (!addConcatenatedNames(Combined, Prefixes, Parts))
      return false;
    Prefixes = std::move(Combined);
  }
  for (const std::string &Name : Prefixes) {
    if (!addName(Names, Name))
      return false;
  }
  return !Prefixes.empty();
}

bool collectStringSetFromFunctionStringArg(Value *Ptr, Value *Len,
                                           MethodNameAnalysis &Analysis,
                                           SmallVectorImpl<std::string> &Names,
                                           unsigned Depth) {
  auto *PtrArg = dyn_cast<Argument>(Ptr);
  auto *LenArg = dyn_cast<Argument>(Len);
  if (!PtrArg || !LenArg)
    return false;

  Function *F = PtrArg->getParent();
  if (!F || F != LenArg->getParent())
    return false;

  unsigned PtrArgNo = PtrArg->getArgNo();
  unsigned LenArgNo = LenArg->getArgNo();
  if (LenArgNo != PtrArgNo + 1 || !PtrArg->getType()->isPointerTy() ||
      !LenArg->getType()->isIntegerTy())
    return false;

  SmallVector<CallBase *, 8> Callers;
  for (User *U : F->users()) {
    auto *CB = dyn_cast<CallBase>(U);
    if (!CB || CB->getCalledFunction() != F)
      return false;
    Callers.push_back(CB);
  }
  if (Callers.empty())
    return false;

  for (CallBase *CB : Callers) {
    if (LenArgNo >= CB->arg_size())
      return false;
    Value *CallPtr = CB->getArgOperand(PtrArgNo);
    Value *CallLen = CB->getArgOperand(LenArgNo);
    if (!CallPtr->getType()->isPointerTy() || !CallLen->getType()->isIntegerTy())
      return false;
    if (!collectStringSet(CallPtr, CallLen, Analysis, Names, Depth + 1))
      return false;
  }
  return true;
}

bool collectStringSetFromFunctionStringValueArg(
    Value *StringValue, MethodNameAnalysis &Analysis,
    SmallVectorImpl<std::string> &Names, unsigned Depth) {
  auto *Arg = dyn_cast<Argument>(StringValue);
  if (!Arg || !Arg->getType()->isStructTy())
    return false;

  Function *F = Arg->getParent();
  if (!F)
    return false;

  unsigned ArgNo = Arg->getArgNo();
  SmallVector<CallBase *, 8> Callers;
  for (User *U : F->users()) {
    auto *CB = dyn_cast<CallBase>(U);
    if (!CB || CB->getCalledFunction() != F || ArgNo >= CB->arg_size())
      return false;
    Callers.push_back(CB);
  }
  if (Callers.empty())
    return false;

  for (CallBase *CB : Callers) {
    Value *CallValue = CB->getArgOperand(ArgNo);
    if (!CallValue->getType()->isStructTy() ||
        !collectStringSetFromStringValue(CallValue, Analysis, Names, Depth + 1))
      return false;
  }
  return true;
}

// Size-oriented pre-link pipelines can deliberately leave small string
// helpers uninlined. Follow a direct callee's return values so a finite set of
// names remains visible to the MethodByName refinement without depending on
// the inliner. Unknown or recursive return flows still fail closed through the
// existing depth bound.
bool collectStringSetFromDirectCallReturn(CallBase *CB,
                                          MethodNameAnalysis &Analysis,
                                          SmallVectorImpl<std::string> &Names,
                                          unsigned Depth) {
  if (!CB)
    return false;

  auto *Callee = dyn_cast<Function>(CB->getCalledOperand()->stripPointerCasts());
  if (!Callee || Callee->isDeclaration())
    return false;

  bool SawReturn = false;
  for (BasicBlock &BB : *Callee) {
    auto *Ret = dyn_cast<ReturnInst>(BB.getTerminator());
    if (!Ret)
      continue;
    Value *ReturnValue = Ret->getReturnValue();
    if (!ReturnValue || !collectStringSetFromStringValue(ReturnValue, Analysis,
                                                         Names, Depth + 1))
      return false;
    SawReturn = true;
  }
  return SawReturn;
}

bool collectStringSetFromStringValue(Value *StringValue,
                                     MethodNameAnalysis &Analysis,
                                     SmallVectorImpl<std::string> &Names,
                                     unsigned Depth) {
  if (Depth > MaxStringAnalysisDepth)
    return false;

  if (auto *C = dyn_cast<Constant>(StringValue))
    return collectStringSetFromStringConstant(C, Analysis, Names, Depth);

  if (auto *CB = dyn_cast<CallBase>(StringValue)) {
    if (collectStringSetFromStringSlice(CB, Analysis, Names, Depth))
      return true;
    if (collectStringSetFromStringConcat(CB, Analysis, Names, Depth))
      return true;
    if (collectStringSetFromStringCat(CB, Analysis, Names, Depth))
      return true;
    if (collectStringSetFromDirectCallReturn(CB, Analysis, Names, Depth))
      return true;
  }

  if (auto *Load = dyn_cast<LoadInst>(StringValue)) {
    if (Constant *Folded = foldConstantLoad(Load, Analysis.DL))
      return collectStringSetFromStringConstant(Folded, Analysis, Names,
                                                Depth + 1);
  }

  if (collectStringSetFromFunctionStringValueArg(StringValue, Analysis, Names,
                                                 Depth))
    return true;

  if (auto *Insert = dyn_cast<InsertValueInst>(StringValue)) {
    Value *Ptr = findInsertedValue(Insert, 0);
    Value *Len = findInsertedValue(Insert, 1);
    if (!Ptr || !Len)
      return false;
    return collectStringSet(Ptr, Len, Analysis, Names, Depth + 1);
  }

  if (auto *Sel = dyn_cast<SelectInst>(StringValue)) {
    return collectStringSetFromStringValue(Sel->getTrueValue(), Analysis, Names,
                                           Depth + 1) &&
           collectStringSetFromStringValue(Sel->getFalseValue(), Analysis,
                                           Names, Depth + 1);
  }

  if (auto *Phi = dyn_cast<PHINode>(StringValue)) {
    for (Value *Incoming : Phi->incoming_values()) {
      if (!collectStringSetFromStringValue(Incoming, Analysis, Names,
                                           Depth + 1))
        return false;
    }
    return true;
  }

  return false;
}

bool collectExtractedStringSet(Value *Ptr, Value *Len,
                               MethodNameAnalysis &Analysis,
                               SmallVectorImpl<std::string> &Names,
                               unsigned Depth) {
  auto *PtrExtract = dyn_cast<ExtractValueInst>(Ptr);
  auto *LenExtract = dyn_cast<ExtractValueInst>(Len);
  auto PtrIndex = singleExtractValueIndex(PtrExtract);
  auto LenIndex = singleExtractValueIndex(LenExtract);
  if (!PtrIndex || *PtrIndex != 0)
    return false;
  Value *StringValue = PtrExtract->getAggregateOperand();
  if (LenIndex && *LenIndex == 1 &&
      StringValue == LenExtract->getAggregateOperand())
    return collectStringSetFromStringValue(StringValue, Analysis, Names,
                                           Depth + 1);

  // Interprocedural constant propagation can replace just the length of a
  // returned string. This occurs for same-length alternatives in optimized
  // DWARF builds on x86-64. Recover the finite return set, but only accept the
  // separate length when it agrees with every candidate: an unrelated length
  // must not turn an unknown lookup into a different, supposedly known name.
  auto *LenC = dyn_cast<ConstantInt>(Len);
  if (!LenC)
    return false;
  SmallVector<std::string, 4> Candidates;
  if (!collectStringSetFromStringValue(StringValue, Analysis, Candidates,
                                       Depth + 1))
    return false;
  for (const std::string &Name : Candidates) {
    if (LenC->getValue() != Name.size())
      return false;
  }
  for (const std::string &Name : Candidates) {
    if (!addName(Names, Name))
      return false;
  }
  return !Candidates.empty();
}

// Collect every possible string from a lowered (ptr, len) pair.
//
// The pass is intentionally all-or-nothing: it returns false as soon as any
// incoming value is unknown. That way a partially understood dynamic
// MethodByName call cannot accidentally lose the generic reflect marker and
// make GlobalDCE drop a method that may still be reachable at runtime.
bool collectStringSet(Value *Ptr, Value *Len, MethodNameAnalysis &Analysis,
                      SmallVectorImpl<std::string> &Names, unsigned Depth) {
  if (Depth > MaxStringAnalysisDepth)
    return false;

  Ptr = Ptr->stripPointerCasts();

  bool FoldedLoad = false;
  if (auto *PtrLoad = dyn_cast<LoadInst>(Ptr)) {
    if (Constant *Folded = foldConstantLoad(PtrLoad, Analysis.DL)) {
      Ptr = Folded;
      FoldedLoad = true;
    }
  }
  if (auto *LenLoad = dyn_cast<LoadInst>(Len)) {
    if (Constant *Folded = foldConstantLoad(LenLoad, Analysis.DL)) {
      Len = Folded;
      FoldedLoad = true;
    }
  }
  if (FoldedLoad)
    return collectStringSet(Ptr, Len, Analysis, Names, Depth + 1);

  if (collectStringSetFromFunctionStringArg(Ptr, Len, Analysis, Names, Depth))
    return true;

  if (collectStringSetFromConstantSlots(dyn_cast<LoadInst>(Ptr),
                                        dyn_cast<LoadInst>(Len), Analysis,
                                        Names, Depth))
    return true;

  if (collectStringSetFromLocalSlots(dyn_cast<LoadInst>(Ptr),
                                     dyn_cast<LoadInst>(Len), Analysis, Names,
                                     Depth))
    return true;

  if (auto *LenC = dyn_cast<ConstantInt>(Len); LenC && LenC->isZero())
    return addName(Names, "");

  if (auto Name = readConstantString(Ptr, Len, Analysis.DL))
    return addName(Names, *Name);

  if (collectExtractedStringSet(Ptr, Len, Analysis, Names, Depth))
    return true;

  auto *PtrSel = dyn_cast<SelectInst>(Ptr);
  auto *LenSel = dyn_cast<SelectInst>(Len);
  if (PtrSel && LenSel && PtrSel->getCondition() == LenSel->getCondition()) {
    return collectStringSet(PtrSel->getTrueValue(), LenSel->getTrueValue(),
                            Analysis, Names, Depth + 1) &&
           collectStringSet(PtrSel->getFalseValue(), LenSel->getFalseValue(),
                            Analysis, Names, Depth + 1);
  }
  if (PtrSel && isa<ConstantInt>(Len)) {
    return collectStringSet(PtrSel->getTrueValue(), Len, Analysis, Names,
                            Depth + 1) &&
           collectStringSet(PtrSel->getFalseValue(), Len, Analysis, Names,
                            Depth + 1);
  }

  auto *PtrPhi = dyn_cast<PHINode>(Ptr);
  auto *LenPhi = dyn_cast<PHINode>(Len);
  if (PtrPhi && LenPhi && PtrPhi->getParent() == LenPhi->getParent() &&
      PtrPhi->getNumIncomingValues() == LenPhi->getNumIncomingValues()) {
    for (unsigned I = 0, E = PtrPhi->getNumIncomingValues(); I != E; ++I) {
      BasicBlock *Incoming = PtrPhi->getIncomingBlock(I);
      int LenIndex = LenPhi->getBasicBlockIndex(Incoming);
      if (LenIndex < 0)
        return false;
      if (!collectStringSet(PtrPhi->getIncomingValue(I),
                            LenPhi->getIncomingValue(LenIndex), Analysis, Names,
                            Depth + 1))
        return false;
    }
    return true;
  }

  return false;
}

std::optional<unsigned> findReflectMethodNameArg(CallBase *ReflectCall) {
  for (unsigned I = 0, E = ReflectCall->arg_size(); I != E; ++I) {
    Attribute Attr = ReflectCall->getParamAttr(I, ReflectMethodByNameArgAttr);
    if (Attr.isStringAttribute())
      return I;
  }
  return std::nullopt;
}

// Optimized C ABI lowering splits a Go string into (ptr, len), with the name
// attribute on the pointer. Debug-preserving builds can retain the original
// aggregate string argument instead. Accept both representations so enabling
// DWARF does not change MethodByName reachability.
bool collectStringSetFromCallArgs(CallBase *ReflectCall,
                                  MethodNameAnalysis &Analysis,
                                  SmallVectorImpl<std::string> &Names) {
  std::optional<unsigned> NameArg = findReflectMethodNameArg(ReflectCall);
  if (!NameArg)
    return false;

  unsigned NextArgIndex = *NameArg;
  return consumeStringCallArgument(ReflectCall, NextArgIndex, Analysis, Names,
                                   0);
}

bool isTypeCheckedLoad(CallBase *CB) {
  if (!CB)
    return false;
  auto *Callee = CB->getCalledFunction();
  return Callee && Callee->getIntrinsicID() == Intrinsic::type_checked_load;
}

bool isAssume(CallBase *CB) {
  if (!CB)
    return false;
  auto *Callee = CB->getCalledFunction();
  return Callee && Callee->getIntrinsicID() == Intrinsic::assume;
}

std::optional<StringRef> checkedLoadTypeID(CallBase *CheckedLoad) {
  if (!isTypeCheckedLoad(CheckedLoad) || CheckedLoad->arg_size() < 3)
    return std::nullopt;
  auto *MDValue = dyn_cast<MetadataAsValue>(CheckedLoad->getArgOperand(2));
  if (!MDValue)
    return std::nullopt;
  auto *TypeID = dyn_cast<MDString>(MDValue->getMetadata());
  if (!TypeID)
    return std::nullopt;
  return TypeID->getString();
}

std::optional<StringRef> typeTestTypeID(CallBase *TypeTest) {
  if (!TypeTest || TypeTest->arg_size() < 2)
    return std::nullopt;
  auto *Callee = TypeTest->getCalledFunction();
  if (!Callee || Callee->getIntrinsicID() != Intrinsic::type_test)
    return std::nullopt;
  auto *MDValue = dyn_cast<MetadataAsValue>(TypeTest->getArgOperand(1));
  auto *TypeID = MDValue ? dyn_cast<MDString>(MDValue->getMetadata()) : nullptr;
  return TypeID ? std::optional<StringRef>(TypeID->getString()) : std::nullopt;
}

struct StaticItabSlot {
  Constant *Target;
};

std::optional<StaticItabSlot> resolveStaticItabSlot(Value *Pointer,
                                                    uint64_t ExtraOffset,
                                                    StringRef TypeID,
                                                    const DataLayout &DL) {
  int64_t PointerOffset = 0;
  Value *Base = GetPointerBaseWithConstantOffset(Pointer, PointerOffset, DL);
  if (!Base || PointerOffset < 0)
    return std::nullopt;
  auto *GV = dyn_cast<GlobalVariable>(Base->stripPointerCasts());
  if (!GV || !GV->getName().starts_with("_llgo_itab$") ||
      !canReadGlobalInitializer(GV))
    return std::nullopt;
  uint64_t Offset = static_cast<uint64_t>(PointerOffset) + ExtraOffset;

  bool HasMatchingSlot = false;
  unsigned SlotKind = GV->getContext().getMDKindID(StaticItabSlotMetadata);
  SmallVector<std::pair<unsigned, MDNode *>, 16> Metadata;
  GV->getAllMetadata(Metadata);
  for (auto [Kind, Node] : Metadata) {
    if (Kind != SlotKind || Node->getNumOperands() < 2)
      continue;
    auto *OffsetMD = dyn_cast<ConstantAsMetadata>(Node->getOperand(0));
    auto *ID = dyn_cast<MDString>(Node->getOperand(1));
    auto *OffsetC =
        OffsetMD ? dyn_cast<ConstantInt>(OffsetMD->getValue()) : nullptr;
    if (OffsetC && ID && OffsetC->getZExtValue() == Offset &&
        ID->getString() == TypeID) {
      HasMatchingSlot = true;
      break;
    }
  }
  if (!HasMatchingSlot)
    return std::nullopt;

  Constant *Target = constantAtByteOffset(GV->getInitializer(), Offset,
                                          Pointer->getType(), DL);
  if (!Target || Target->isNullValue())
    return std::nullopt;
  return StaticItabSlot{Target};
}

std::optional<uint64_t> checkedLoadOffset(CallBase *CheckedLoad) {
  if (!isTypeCheckedLoad(CheckedLoad) || CheckedLoad->arg_size() < 2)
    return std::nullopt;
  auto *Offset = dyn_cast<ConstantInt>(CheckedLoad->getArgOperand(1));
  if (!Offset || Offset->isNegative() || Offset->getValue().getActiveBits() > 64)
    return std::nullopt;
  return Offset->getZExtValue();
}

Constant *collectStaticItabArgumentTarget(Argument *Arg, ArrayRef<unsigned> Indices,
                                          uint64_t PointerOffset,
                                          uint64_t LoadOffset, StringRef TypeID,
                                          const DataLayout &DL);

bool isNewItabCall(CallBase *CB) {
  if (!CB)
    return false;
  auto *Callee =
      dyn_cast<Function>(CB->getCalledOperand()->stripPointerCasts());
  return Callee && Callee->getName().ends_with("runtime.NewItab");
}

GlobalVariable *findStaticItabTemplate(Module &M, CallBase *NewItab) {
  if (!isNewItabCall(NewItab) || NewItab->arg_size() < 2)
    return nullptr;
  Value *Interface = NewItab->getArgOperand(0)->stripPointerCasts();
  Value *Concrete = NewItab->getArgOperand(1)->stripPointerCasts();
  for (GlobalVariable &GV : M.globals()) {
    if (!GV.getName().starts_with("_llgo_itab$") ||
        !canReadGlobalInitializer(&GV))
      continue;
    Constant *Init = GV.getInitializer();
    Constant *TemplateInterface = Init->getAggregateElement(0u);
    Constant *TemplateConcrete = Init->getAggregateElement(1u);
    if (!TemplateInterface || !TemplateConcrete)
      continue;
    if (TemplateInterface->stripPointerCasts() == Interface &&
        TemplateConcrete->stripPointerCasts() == Concrete)
      return &GV;
  }
  return nullptr;
}

std::optional<StaticItabSlot> resolveNewItabSlot(Module &M, CallBase *NewItab,
                                                 uint64_t Offset,
                                                 StringRef TypeID,
                                                 const DataLayout &DL) {
  GlobalVariable *Template = findStaticItabTemplate(M, NewItab);
  if (!Template)
    return std::nullopt;
  return resolveStaticItabSlot(Template, Offset, TypeID, DL);
}

Constant *collectStaticItabArgumentTarget(Argument *Arg, ArrayRef<unsigned> Indices,
                                          uint64_t PointerOffset,
                                          uint64_t LoadOffset, StringRef TypeID,
                                          const DataLayout &DL) {
  Function *F = Arg->getParent();
  if (!F->hasLocalLinkage())
    return nullptr;
  Constant *Target = nullptr;
  bool SawCall = false;
  for (User *U : F->users()) {
    auto *CB = dyn_cast<CallBase>(U);
    if (!CB || CB->getCalledOperand()->stripPointerCasts() != F ||
        Arg->getArgNo() >= CB->arg_size())
      return nullptr;
    Value *Actual = CB->getArgOperand(Arg->getArgNo());
    if (!Indices.empty()) {
      // Aggregate ABIs keep the interface's itab in a struct argument.
      // Recover only a proven field value; an unknown caller must retain
      // the checked load and its broad method root.
      Actual = FindInsertedValue(Actual, Indices);
      if (!Actual)
        return nullptr;
    }
    auto Slot =
        resolveStaticItabSlot(Actual, PointerOffset + LoadOffset, TypeID, DL);
    CallBase *NewItab = nullptr;
    if (!Slot) {
      NewItab = dyn_cast<CallBase>(Actual->stripPointerCasts());
      Slot = resolveNewItabSlot(*F->getParent(), NewItab,
                                PointerOffset + LoadOffset, TypeID, DL);
    }
    if (!Slot)
      return nullptr;
    Constant *Candidate = dyn_cast<Constant>(Slot->Target->stripPointerCasts());
    if (!Candidate)
      return nullptr;
    if (Target && Candidate != Target)
      return nullptr;
    Target = Candidate;
    SawCall = true;
  }
  return SawCall ? Target : nullptr;
}

bool devirtualizeStaticItabCalls(Module &M, const DataLayout &DL) {
  struct Replacement {
    CallBase *CheckedLoad;
    Constant *Target;
  };
  SmallVector<Replacement, 32> Candidates;
  DenseMap<StringRef, unsigned> CheckedLoadsByTypeID;
  DenseMap<StringRef, unsigned> TypeTestsByTypeID;
  DenseMap<StringRef, unsigned> CandidatesByTypeID;
  DenseMap<StringRef, SmallVector<CallBase *, 4>> CheckedLoadSitesByTypeID;
  SmallPtrSet<CallBase *, 32> CandidateLoads;
  for (Function &F : M) {
    for (BasicBlock &BB : F) {
      for (Instruction &I : BB) {
        auto *CheckedLoad = dyn_cast<CallBase>(&I);
        if (auto TypeID = typeTestTypeID(CheckedLoad)) {
          if (TypeID->starts_with("go.method.") &&
              *TypeID != ReflectValueMethodTypeID &&
              !TypeID->starts_with(ReflectValueMethodTypeIDPrefix) &&
              *TypeID != ReflectTypeMethodTypeID &&
              !TypeID->starts_with(ReflectTypeMethodTypeIDPrefix))
            ++TypeTestsByTypeID[*TypeID];
          continue;
        }
        auto TypeID = checkedLoadTypeID(CheckedLoad);
        auto LoadOffset = checkedLoadOffset(CheckedLoad);
        bool IsReflect =
            TypeID && (*TypeID == ReflectValueMethodTypeID ||
                       TypeID->starts_with(ReflectValueMethodTypeIDPrefix) ||
                       *TypeID == ReflectTypeMethodTypeID ||
                       TypeID->starts_with(ReflectTypeMethodTypeIDPrefix));
        if (!TypeID || !TypeID->starts_with("go.method.") || IsReflect)
          continue;
        ++CheckedLoadsByTypeID[*TypeID];
        CheckedLoadSitesByTypeID[*TypeID].push_back(CheckedLoad);
        if (!LoadOffset || CheckedLoad->arg_empty())
          continue;
        auto *ResultTy = dyn_cast<StructType>(CheckedLoad->getType());
        if (!ResultTy || ResultTy->getNumElements() != 2)
          continue;

        Constant *Target = nullptr;
        if (auto Slot = resolveStaticItabSlot(CheckedLoad->getArgOperand(0),
                                              *LoadOffset, *TypeID, DL)) {
          Target = Slot->Target;
        } else {
          int64_t PointerOffset = 0;
          Value *Base = GetPointerBaseWithConstantOffset(
              CheckedLoad->getArgOperand(0), PointerOffset, DL);
          auto *Arg = Base && PointerOffset >= 0
                          ? dyn_cast<Argument>(Base->stripPointerCasts())
                          : nullptr;
          ArrayRef<unsigned> Indices;
          if (!Arg && Base && PointerOffset >= 0) {
            if (auto *Extract = dyn_cast<ExtractValueInst>(Base)) {
              Arg = dyn_cast<Argument>(Extract->getAggregateOperand());
              Indices = Extract->getIndices();
            }
          }
          if (Arg) {
            Target = collectStaticItabArgumentTarget(
                Arg, Indices, static_cast<uint64_t>(PointerOffset), *LoadOffset,
                *TypeID, DL);
          } else if (auto *NewItab =
                         Base ? dyn_cast<CallBase>(Base->stripPointerCasts())
                              : nullptr) {
            auto Slot =
                PointerOffset >= 0
                    ? resolveNewItabSlot(M, NewItab,
                                         static_cast<uint64_t>(PointerOffset) +
                                             *LoadOffset,
                                         *TypeID, DL)
                    : std::nullopt;
            if (Slot) {
              Target = Slot->Target;
            }
          }
          if (Target) {
            Candidates.push_back({CheckedLoad, Target});
            ++CandidatesByTypeID[*TypeID];
            CandidateLoads.insert(CheckedLoad);
          }
          continue;
        }
        if (Target) {
          Candidates.push_back({CheckedLoad, Target});
          ++CandidatesByTypeID[*TypeID];
          CandidateLoads.insert(CheckedLoad);
        }
      }
    }
  }

  // Devirtualize each proven NewItab context independently. A remaining
  // checked load or type test with the same signature-wide type ID still keeps
  // the broad method root alive, but that must not prevent a known call site
  // from becoming a direct call. Once the final dynamic use disappears, the
  // type ID loses all IR users and the broad root goes away naturally.
  if (std::getenv("LLGO_LTO_PLUGIN_VERBOSE")) {
    for (auto [TypeID, Count] : CandidatesByTypeID) {
      unsigned Total = CheckedLoadsByTypeID.lookup(TypeID);
      unsigned TypeTests = TypeTestsByTypeID.lookup(TypeID);
      if (Count == Total && TypeTests == 0)
        errs() << "llgo-lto-plugin: removed method root " << TypeID << " ("
               << Count << " checked loads)\n";
      else
        errs() << "llgo-lto-plugin: kept method root " << TypeID
               << " (resolved " << Count << " of " << Total
               << " checked loads, " << TypeTests << " type tests)\n";
      if ((Count != Total || TypeTests != 0) &&
          (Total <= 16 || Count + 2 >= Total)) {
        for (CallBase *CheckedLoad : CheckedLoadSitesByTypeID[TypeID]) {
          if (CandidateLoads.contains(CheckedLoad))
            continue;
          errs() << "  unresolved in " << CheckedLoad->getFunction()->getName()
                 << ": base=" << *CheckedLoad->getArgOperand(0) << '\n';
        }
      }
    }
  }

  for (Replacement &R : Candidates) {
    CallBase *CheckedLoad = R.CheckedLoad;
    Constant *Target = R.Target;
    auto *ResultTy = cast<StructType>(CheckedLoad->getType());
    IRBuilder<> B(CheckedLoad);
    Value *Result = PoisonValue::get(ResultTy);
    Result = B.CreateInsertValue(Result, Target, {0});
    Result = B.CreateInsertValue(Result, B.getTrue(), {1});
    CheckedLoad->replaceAllUsesWith(Result);
    CheckedLoad->eraseFromParent();
  }
  if (!Candidates.empty() && std::getenv("LLGO_LTO_PLUGIN_VERBOSE"))
    errs() << "llgo-lto-plugin: devirtualized " << Candidates.size()
           << " static itab calls\n";
  return !Candidates.empty();
}

bool eraseStaticItabTemplatePreservation(Module &M) {
  bool Changed = false;
  removeFromUsedLists(M, [&](Constant *C) {
    auto *GV = dyn_cast<GlobalVariable>(C->stripPointerCasts());
    bool Remove = GV && GV->getName().starts_with("_llgo_itab$");
    Changed |= Remove;
    return Remove;
  });
  // Type metadata is intentionally not an IR use.  Once compiler.used has
  // been removed, erase dormant templates before GlobalDCE builds its type-id
  // candidate sets; otherwise an unreachable template can still make its
  // method look like a possible virtual-call target.
  for (GlobalVariable &GV : llvm::make_early_inc_range(M.globals())) {
    GV.removeDeadConstantUsers();
    if (GV.getName().starts_with("_llgo_itab$") && GV.use_empty()) {
      GV.eraseFromParent();
      Changed = true;
    }
  }
  return Changed;
}

// Remove the original broad marker:
//
//   %r = call @llvm.type.checked.load(..., !"go.method.*.reflect")
//   %ok = extractvalue %r, 1
//   call @llvm.assume(%ok)
//
// The pointer result is intentionally unused in LLGo's GlobalDCE markers, so
// the pass only erases this pattern when all uses match the marker shape. If a
// future IR change gives the checked-load result a real data dependency, the
// pass fails loudly instead of silently changing semantics.
bool eraseGenericCheckedLoad(CallBase *CheckedLoad) {
  SmallVector<Instruction *, 4> ToErase;
  for (User *U : make_early_inc_range(CheckedLoad->users())) {
    auto *Extract = dyn_cast<ExtractValueInst>(U);
    if (!Extract || Extract->getNumIndices() != 1)
      return false;
    unsigned Index = Extract->getIndices()[0];
    if (Index == 0) {
      if (!Extract->use_empty())
        return false;
      ToErase.push_back(Extract);
      continue;
    }
    if (Index != 1)
      return false;
    for (User *EU : make_early_inc_range(Extract->users())) {
      auto *Assume = dyn_cast<CallBase>(EU);
      if (!isAssume(Assume))
        return false;
      ToErase.push_back(Assume);
    }
    ToErase.push_back(Extract);
  }

  for (Instruction *I : ToErase) {
    if (!I->use_empty())
      return false;
    I->eraseFromParent();
  }
  if (!CheckedLoad->use_empty())
    return false;
  CheckedLoad->eraseFromParent();
  return true;
}

// Replace one generic "some method may be reflected" marker with a disjunction
// of name-specific markers. The name-specific type IDs are emitted on ABI
// method slots by LLGo, so GlobalDCE can now keep only methods whose names are
// proven reachable by this call.
void insertMethodNameChecks(CallBase *GenericLoad, ArrayRef<std::string> Names,
                            StringRef Prefix) {
  IRBuilder<> B(GenericLoad);
  LLVMContext &Ctx = GenericLoad->getContext();
  SmallVector<Value *, 8> OKs;
  for (const std::string &Name : Names) {
    std::string TypeID = (Prefix + Name).str();
    Value *MDVal = MetadataAsValue::get(Ctx, MDString::get(Ctx, TypeID));
    Value *Checked = B.CreateIntrinsic(
        Intrinsic::type_checked_load, {},
        {GenericLoad->getArgOperand(0), GenericLoad->getArgOperand(1), MDVal});
    OKs.push_back(B.CreateExtractValue(Checked, {1}));
  }
  if (OKs.empty())
    return;

  Value *AnyOK = OKs.front();
  for (Value *OK : ArrayRef<Value *>(OKs).drop_front())
    AnyOK = B.CreateOr(AnyOK, OK);
  B.CreateIntrinsic(Intrinsic::assume, {}, {AnyOK});
}

bool isReflectMethodCheckedLoad(CallBase *CheckedLoad,
                                StringRef GenericTypeID) {
  auto TypeID = checkedLoadTypeID(CheckedLoad);
  return TypeID && *TypeID == GenericTypeID;
}

bool isReflectTypeMethodCheckedLoad(CallBase *CheckedLoad) {
  auto TypeID = checkedLoadTypeID(CheckedLoad);
  return TypeID && (*TypeID == ReflectTypeMethodTypeID ||
                    TypeID->starts_with(ReflectTypeMethodTypeIDPrefix));
}

std::optional<uint64_t> aggregateByteOffset(Type *Ty,
                                            ArrayRef<unsigned> Indices,
                                            const DataLayout &DL) {
  uint64_t Offset = 0;
  for (unsigned Index : Indices) {
    if (auto *StructTy = dyn_cast<StructType>(Ty)) {
      if (!StructTy->isSized() || Index >= StructTy->getNumElements())
        return std::nullopt;
      Offset += DL.getStructLayout(StructTy)->getElementOffset(Index);
      Ty = StructTy->getElementType(Index);
      continue;
    }
    if (auto *ArrayTy = dyn_cast<ArrayType>(Ty)) {
      if (Index >= ArrayTy->getNumElements())
        return std::nullopt;
      Type *ElemTy = ArrayTy->getElementType();
      Offset += Index * DL.getTypeAllocSize(ElemTy);
      Ty = ElemTy;
      continue;
    }
    return std::nullopt;
  }
  return Offset;
}

struct ReflectFuncStorage {
  AllocaInst *Base;
  uint64_t Offset;
  uint64_t Size;
};

// Recover the byte occupied by Method.Func's code pointer. The frontend emits
// the checked-load from an extract of a value loaded out of the Method result,
// so this walk is independent of the concrete Go ABI aggregate shape.
std::optional<ReflectFuncStorage> findReflectFuncStorage(CallBase *CheckedLoad,
                                                         const DataLayout &DL) {
  if (!isReflectTypeMethodCheckedLoad(CheckedLoad) || CheckedLoad->arg_empty())
    return std::nullopt;

  Value *V = CheckedLoad->getArgOperand(0);
  uint64_t Offset = 0;
  uint64_t Size = DL.getTypeStoreSize(V->getType());
  for (unsigned Depth = 0; Depth != MaxReflectFuncAnalysisDepth; ++Depth) {
    if (auto *Cast = dyn_cast<CastInst>(V)) {
      if (!isa<BitCastInst>(Cast) && !isa<AddrSpaceCastInst>(Cast))
        return std::nullopt;
      if (DL.getTypeStoreSize(Cast->getType()) !=
          DL.getTypeStoreSize(Cast->getOperand(0)->getType()))
        return std::nullopt;
      V = Cast->getOperand(0);
      continue;
    }
    if (auto *Extract = dyn_cast<ExtractElementInst>(V)) {
      auto *Index = dyn_cast<ConstantInt>(Extract->getIndexOperand());
      auto *VectorTy =
          dyn_cast<FixedVectorType>(Extract->getVectorOperand()->getType());
      if (!Index || Index->isNegative() || !VectorTy ||
          Index->getZExtValue() >= VectorTy->getNumElements())
        return std::nullopt;
      Offset += Index->getZExtValue() *
                DL.getTypeAllocSize(VectorTy->getElementType());
      V = Extract->getVectorOperand();
      continue;
    }
    if (auto *Extract = dyn_cast<ExtractValueInst>(V)) {
      auto ExtractOffset = aggregateByteOffset(
          Extract->getAggregateOperand()->getType(), Extract->getIndices(), DL);
      if (!ExtractOffset)
        return std::nullopt;
      Offset += *ExtractOffset;
      V = Extract->getAggregateOperand();
      continue;
    }
    if (auto *Freeze = dyn_cast<FreezeInst>(V)) {
      V = Freeze->getOperand(0);
      continue;
    }
    auto *Load = dyn_cast<LoadInst>(V);
    if (!Load || !Load->isSimple())
      return std::nullopt;

    uint64_t LoadSize = DL.getTypeStoreSize(Load->getType());
    if (Offset > LoadSize || Size > LoadSize - Offset)
      return std::nullopt;
    int64_t LoadOffset = 0;
    Value *Base = GetPointerBaseWithConstantOffset(Load->getPointerOperand(),
                                                   LoadOffset, DL);
    auto *Alloca =
        Base ? dyn_cast<AllocaInst>(Base->stripPointerCasts()) : nullptr;
    if (!Alloca || Alloca->isArrayAllocation() || LoadOffset < 0)
      return std::nullopt;
    uint64_t AllocaSize = DL.getTypeAllocSize(Alloca->getAllocatedType());
    uint64_t FinalOffset = static_cast<uint64_t>(LoadOffset);
    if (FinalOffset > AllocaSize || Offset > AllocaSize - FinalOffset ||
        Size > AllocaSize - FinalOffset - Offset)
      return std::nullopt;
    return ReflectFuncStorage{Alloca, FinalOffset + Offset, Size};
  }
  return std::nullopt;
}

bool regionsOverlap(uint64_t AOffset, uint64_t ASize, uint64_t BOffset,
                    uint64_t BSize) {
  if (ASize == 0 || BSize == 0)
    return false;
  if (AOffset < BOffset)
    return BOffset - AOffset < ASize;
  return AOffset - BOffset < BSize;
}

struct TrackedReflectFuncRegion {
  Value *Base;
  uint64_t Offset;
  uint64_t Size;
};

bool markReflectFuncRegionSeen(SmallVectorImpl<TrackedReflectFuncRegion> &Seen,
                               Value *Base, uint64_t Offset, uint64_t Size) {
  for (const TrackedReflectFuncRegion &Region : Seen) {
    if (Region.Base == Base && Region.Offset == Offset && Region.Size == Size)
      return false;
  }
  Seen.push_back({Base, Offset, Size});
  return true;
}

// Follow only the bytes containing Method.Func's code pointer. Loads turn a
// storage region into an SSA-value region; local stores turn it back into a
// storage region. Extracts of sibling Method fields do not overlap and are
// ignored. Any call, return, non-local store, pointer escape, non-constant
// offset, or unrecognized IR shape fails closed and keeps the checked-load.
class ReflectFuncUseAnalysis {
  const DataLayout &DL;
  SmallVector<TrackedReflectFuncRegion, 32> SeenStorage;
  SmallVector<TrackedReflectFuncRegion, 64> SeenValues;

  bool analyzeValue(Value *V, uint64_t Offset, uint64_t Size, unsigned Depth) {
    if (Depth > MaxReflectFuncAnalysisDepth)
      return false;
    if (!markReflectFuncRegionSeen(SeenValues, V, Offset, Size))
      return true;

    for (User *U : V->users()) {
      if (auto *Extract = dyn_cast<ExtractElementInst>(U)) {
        if (Extract->getVectorOperand() != V)
          return false;
        auto *Index = dyn_cast<ConstantInt>(Extract->getIndexOperand());
        auto *VectorTy = dyn_cast<FixedVectorType>(V->getType());
        if (!Index || Index->isNegative() || !VectorTy ||
            Index->getZExtValue() >= VectorTy->getNumElements())
          return false;
        uint64_t ElemOffset = Index->getZExtValue() *
                              DL.getTypeAllocSize(VectorTy->getElementType());
        uint64_t ElemSize = DL.getTypeStoreSize(Extract->getType());
        if (!regionsOverlap(Offset, Size, ElemOffset, ElemSize))
          continue;
        uint64_t Start = std::max(Offset, ElemOffset);
        uint64_t End = std::min(Offset + Size, ElemOffset + ElemSize);
        if (!analyzeValue(Extract, Start - ElemOffset, End - Start, Depth + 1))
          return false;
        continue;
      }

      if (auto *Extract = dyn_cast<ExtractValueInst>(U)) {
        if (Extract->getAggregateOperand() != V)
          return false;
        auto ElemOffset =
            aggregateByteOffset(V->getType(), Extract->getIndices(), DL);
        if (!ElemOffset)
          return false;
        uint64_t ElemSize = DL.getTypeStoreSize(Extract->getType());
        if (!regionsOverlap(Offset, Size, *ElemOffset, ElemSize))
          continue;
        uint64_t Start = std::max(Offset, *ElemOffset);
        uint64_t End = std::min(Offset + Size, *ElemOffset + ElemSize);
        if (!analyzeValue(Extract, Start - *ElemOffset, End - Start, Depth + 1))
          return false;
        continue;
      }

      if (auto *Insert = dyn_cast<InsertValueInst>(U)) {
        auto ElemOffset =
            aggregateByteOffset(Insert->getType(), Insert->getIndices(), DL);
        if (!ElemOffset)
          return false;
        uint64_t ElemSize =
            DL.getTypeStoreSize(Insert->getInsertedValueOperand()->getType());
        if (Insert->getAggregateOperand() == V) {
          if (!regionsOverlap(Offset, Size, *ElemOffset, ElemSize)) {
            if (!analyzeValue(Insert, Offset, Size, Depth + 1))
              return false;
          } else if (!(*ElemOffset <= Offset &&
                       Offset + Size <= *ElemOffset + ElemSize)) {
            return false;
          }
          continue;
        }
        if (Insert->getInsertedValueOperand() == V) {
          if (!analyzeValue(Insert, *ElemOffset + Offset, Size, Depth + 1))
            return false;
          continue;
        }
        return false;
      }

      if (auto *Store = dyn_cast<StoreInst>(U)) {
        if (Store->getValueOperand() != V || !Store->isSimple())
          return false;
        int64_t StoreOffset = 0;
        Value *StoreBase = GetPointerBaseWithConstantOffset(
            Store->getPointerOperand(), StoreOffset, DL);
        auto *Alloca =
            StoreBase ? dyn_cast<AllocaInst>(StoreBase->stripPointerCasts())
                      : nullptr;
        if (!Alloca || Alloca->isArrayAllocation() || StoreOffset < 0)
          return false;
        uint64_t DestOffset = static_cast<uint64_t>(StoreOffset);
        uint64_t AllocaSize = DL.getTypeAllocSize(Alloca->getAllocatedType());
        if (DestOffset > AllocaSize || Offset > AllocaSize - DestOffset ||
            Size > AllocaSize - DestOffset - Offset ||
            !analyzeStorage(Alloca, DestOffset + Offset, Size, Depth + 1))
          return false;
        continue;
      }

      if (auto *Cast = dyn_cast<CastInst>(U)) {
        if ((!isa<BitCastInst>(Cast) && !isa<AddrSpaceCastInst>(Cast)) ||
            DL.getTypeStoreSize(Cast->getType()) !=
                DL.getTypeStoreSize(V->getType()) ||
            !analyzeValue(Cast, Offset, Size, Depth + 1))
          return false;
        continue;
      }
      if (auto *Freeze = dyn_cast<FreezeInst>(U)) {
        if (!analyzeValue(Freeze, Offset, Size, Depth + 1))
          return false;
        continue;
      }
      if (auto *Phi = dyn_cast<PHINode>(U)) {
        if (!analyzeValue(Phi, Offset, Size, Depth + 1))
          return false;
        continue;
      }
      if (auto *Select = dyn_cast<SelectInst>(U)) {
        if ((Select->getTrueValue() != V && Select->getFalseValue() != V) ||
            !analyzeValue(Select, Offset, Size, Depth + 1))
          return false;
        continue;
      }

      if (auto *CB = dyn_cast<CallBase>(U)) {
        if (!CB->arg_empty() && CB->getArgOperand(0) == V &&
            isReflectTypeMethodCheckedLoad(CB))
          continue;
        return false;
      }
      return false;
    }
    return true;
  }

  bool analyzeStoragePointer(Value *Ptr, AllocaInst *Base, uint64_t Offset,
                             uint64_t Size,
                             SmallPtrSetImpl<Value *> &SeenPointers,
                             unsigned Depth) {
    if (Depth > MaxReflectFuncAnalysisDepth)
      return false;
    if (!SeenPointers.insert(Ptr).second)
      return true;

    for (User *U : Ptr->users()) {
      if (isa<GetElementPtrInst>(U) || isa<BitCastInst>(U) ||
          isa<AddrSpaceCastInst>(U)) {
        auto *Derived = cast<Value>(U);
        int64_t DerivedOffset = 0;
        Value *DerivedBase =
            GetPointerBaseWithConstantOffset(Derived, DerivedOffset, DL);
        if (!DerivedBase || DerivedBase->stripPointerCasts() != Base ||
            DerivedOffset < 0 ||
            !analyzeStoragePointer(Derived, Base, Offset, Size, SeenPointers,
                                   Depth + 1))
          return false;
        continue;
      }

      if (auto *Load = dyn_cast<LoadInst>(U)) {
        if (Load->getPointerOperand() != Ptr || !Load->isSimple())
          return false;
        int64_t LoadOffset = 0;
        Value *LoadBase = GetPointerBaseWithConstantOffset(
            Load->getPointerOperand(), LoadOffset, DL);
        if (!LoadBase || LoadBase->stripPointerCasts() != Base ||
            LoadOffset < 0)
          return false;
        uint64_t LoadStart = static_cast<uint64_t>(LoadOffset);
        uint64_t LoadSize = DL.getTypeStoreSize(Load->getType());
        if (!regionsOverlap(Offset, Size, LoadStart, LoadSize))
          continue;
        uint64_t Start = std::max(Offset, LoadStart);
        uint64_t End = std::min(Offset + Size, LoadStart + LoadSize);
        if (!analyzeValue(Load, Start - LoadStart, End - Start, Depth + 1))
          return false;
        continue;
      }

      if (auto *Store = dyn_cast<StoreInst>(U)) {
        if (Store->getPointerOperand() == Ptr &&
            Store->getValueOperand() != Ptr && Store->isSimple())
          continue;
        return false;
      }

      if (auto *II = dyn_cast<IntrinsicInst>(U)) {
        if (II->getIntrinsicID() == Intrinsic::lifetime_start ||
            II->getIntrinsicID() == Intrinsic::lifetime_end)
          continue;
      }

      if (auto *CB = dyn_cast<CallBase>(U)) {
        if (CB->getCalledOperand() == Ptr)
          return false;
        bool HasSRetUse = false;
        bool OnlySRetUses = true;
        for (unsigned I = 0, E = CB->arg_size(); I != E; ++I) {
          if (CB->getArgOperand(I) == Ptr) {
            if (!CB->paramHasAttr(I, Attribute::StructRet)) {
              OnlySRetUses = false;
              break;
            }
            HasSRetUse = true;
          }
        }
        if (HasSRetUse && OnlySRetUses)
          continue;
      }
      return false;
    }
    return true;
  }

  bool analyzeStorage(AllocaInst *Base, uint64_t Offset, uint64_t Size,
                      unsigned Depth) {
    if (Depth > MaxReflectFuncAnalysisDepth)
      return false;
    if (!markReflectFuncRegionSeen(SeenStorage, Base, Offset, Size))
      return true;
    SmallPtrSet<Value *, 32> SeenPointers;
    return analyzeStoragePointer(Base, Base, Offset, Size, SeenPointers,
                                 Depth + 1);
  }

public:
  explicit ReflectFuncUseAnalysis(const DataLayout &DL) : DL(DL) {}

  bool isUnobserved(const ReflectFuncStorage &Storage) {
    return analyzeStorage(Storage.Base, Storage.Offset, Storage.Size, 0);
  }
};

bool eraseUnobservedReflectTypeMethodFuncs(Module &M, const DataLayout &DL) {
  SmallVector<CallBase *, 16> CheckedLoads;
  for (Function &F : M) {
    for (BasicBlock &BB : F) {
      for (Instruction &I : BB) {
        auto *CB = dyn_cast<CallBase>(&I);
        if (isReflectTypeMethodCheckedLoad(CB))
          CheckedLoads.push_back(CB);
      }
    }
  }

  SmallVector<CallBase *, 16> ToErase;
  for (CallBase *CheckedLoad : CheckedLoads) {
    auto Storage = findReflectFuncStorage(CheckedLoad, DL);
    if (!Storage)
      continue;
    ReflectFuncUseAnalysis Analysis(DL);
    if (Analysis.isUnobserved(*Storage))
      ToErase.push_back(CheckedLoad);
  }

  for (CallBase *CheckedLoad : ToErase) {
    if (!eraseGenericCheckedLoad(CheckedLoad))
      report_fatal_error(
          "llgo-lto-plugin: failed to erase unobserved reflect Method.Func "
          "check");
  }
  if (!ToErase.empty() && std::getenv("LLGO_LTO_PLUGIN_VERBOSE"))
    errs() << "llgo-lto-plugin: erased " << ToErase.size()
           << " unobserved reflect Type Method.Func checks\n";
  return !ToErase.empty();
}

Value *getSRetArg(CallBase *CB) {
  for (unsigned I = 0, E = CB->arg_size(); I != E; ++I) {
    if (CB->paramHasAttr(I, Attribute::StructRet))
      return CB->getArgOperand(I);
  }
  return nullptr;
}

Value *getSRetStorage(CallBase *CB) {
  Value *SRet = getSRetArg(CB);
  return SRet ? SRet->stripPointerCasts() : nullptr;
}

void addReflectMethodCheckedLoad(CallBase *CheckedLoad, StringRef GenericTypeID,
                                 SmallPtrSetImpl<CallBase *> &SeenLoads,
                                 SmallVectorImpl<CallBase *> &Loads) {
  if (isReflectMethodCheckedLoad(CheckedLoad, GenericTypeID) &&
      SeenLoads.insert(CheckedLoad).second)
    Loads.push_back(CheckedLoad);
}

// MethodByName returns through an sret slot after C ABI lowering. LLGo then
// emits the generic reflect checked-load from the method value extracted out of
// that slot. This use-def walk is intentionally limited to value-preserving IR
// around that slot: GEPs into the sret object, loads from those fields, and
// scalar/aggregate extractions from the loaded values. It avoids a broad CFG
// scan while still covering both lowered shapes:
//
//   reflect.Value.MethodByName:
//     call @reflect.Value.MethodByName(sret %ret, ...)
//     %raw = load <2 x ptr>, ptr %ret
//     %fn = extractelement <2 x ptr> %raw, 1
//     call @llvm.type.checked.load(ptr %fn, ..., !"go.method.value.reflect")
//
//   reflect.Type.MethodByName:
//     call %methodByName(sret %ret, ...)
//     ... branch on the ok field ...
//     %raw = load <2 x ptr>, ptr gep(%ret, method.func)
//     %fn = extractelement <2 x ptr> %raw, 1
//     call @llvm.type.checked.load(ptr %fn, ..., !"go.method.type.reflect")
void collectSRetReflectMethodCheckedLoads(
    Value *V, StringRef GenericTypeID, SmallPtrSetImpl<Value *> &SeenValues,
    SmallPtrSetImpl<CallBase *> &SeenLoads, SmallVectorImpl<CallBase *> &Loads,
    unsigned Depth = 0) {
  if (!V || Depth > 16 || !SeenValues.insert(V).second)
    return;

  for (User *U : V->users()) {
    if (auto *CB = dyn_cast<CallBase>(U)) {
      addReflectMethodCheckedLoad(CB, GenericTypeID, SeenLoads, Loads);
      continue;
    }

    auto *I = dyn_cast<Instruction>(U);
    if (!I)
      continue;
    if (isa<GetElementPtrInst>(I) || isa<LoadInst>(I) ||
        isa<ExtractElementInst>(I) || isa<ExtractValueInst>(I) ||
        isa<CastInst>(I) || isa<SelectInst>(I) || isa<PHINode>(I)) {
      collectSRetReflectMethodCheckedLoads(I, GenericTypeID, SeenValues,
                                           SeenLoads, Loads, Depth + 1);
    }
  }
}

class LLGOLTOPreGlobalDCEPass : public PassInfoMixin<LLGOLTOPreGlobalDCEPass> {
public:
  PreservedAnalyses run(Module &M, ModuleAnalysisManager &) {
    const DataLayout &DL = M.getDataLayout();
    bool Changed = devirtualizeStaticItabCalls(M, DL);
    Changed |= eraseStaticItabTemplatePreservation(M);
    Changed |= eraseUnobservedReflectTypeMethodFuncs(M, DL);

    SmallVector<CallBase *, 16> Calls;
    for (Function &F : M) {
      for (BasicBlock &BB : F) {
        for (Instruction &I : BB) {
          auto *CB = dyn_cast<CallBase>(&I);
          if (!CB || !CB->hasFnAttr(ReflectMethodByNameCallAttr))
            continue;
          Calls.push_back(CB);
        }
      }
    }

    DenseMap<CallBase *, Value *> SRetStorageByCall;
    DenseMap<Value *, SmallVector<CallBase *, 4>> CallsBySRetStorage;
    for (CallBase *ReflectCall : Calls) {
      Value *SRetStorage = getSRetStorage(ReflectCall);
      SRetStorageByCall.insert({ReflectCall, SRetStorage});
      if (SRetStorage)
        CallsBySRetStorage[SRetStorage].push_back(ReflectCall);
    }

    MethodNameAnalysis Analysis(DL);
    SmallPtrSet<CallBase *, 16> ProcessedCalls;
    for (CallBase *ReflectCall : Calls) {
      if (!ProcessedCalls.insert(ReflectCall).second)
        continue;

      Attribute KindAttr = ReflectCall->getFnAttr(ReflectMethodByNameCallAttr);
      if (!KindAttr.isStringAttribute() || ReflectCall->arg_empty())
        continue;

      StringRef Prefix;
      StringRef GenericTypeID;
      StringRef Kind = KindAttr.getValueAsString();
      if (Kind == ReflectMethodByNameValueKind) {
        Prefix = ReflectValueMethodTypeIDPrefix;
        GenericTypeID = ReflectValueMethodTypeID;
      } else if (Kind == ReflectMethodByNameTypeKind) {
        Prefix = ReflectTypeMethodTypeIDPrefix;
        GenericTypeID = ReflectTypeMethodTypeID;
      } else {
        continue;
      }

      // Optimizations can leave several MethodByName calls sharing one sret
      // slot. The checked-load walk starts from the slot and sees the loads for
      // all of those calls. Refine them with the union of every provable name
      // instead of letting the first call claim all of them. If any name is
      // unknown, leave the generic markers intact so GlobalDCE remains
      // conservative.
      Value *SRetStorage = SRetStorageByCall.lookup(ReflectCall);
      SmallVector<CallBase *, 4> SharedCalls{ReflectCall};
      if (SRetStorage) {
        for (CallBase *Candidate :
             CallsBySRetStorage.find(SRetStorage)->second) {
          if (Candidate == ReflectCall)
            continue;
          Attribute CandidateKind =
              Candidate->getFnAttr(ReflectMethodByNameCallAttr);
          if (!CandidateKind.isStringAttribute() ||
              CandidateKind.getValueAsString() != Kind)
            continue;
          SharedCalls.push_back(Candidate);
          ProcessedCalls.insert(Candidate);
        }
      }

      SmallVector<std::string, 4> Names;
      bool KnownNames = true;
      // The bounded name budget applies to the combined group. Exceeding it
      // leaves every generic marker intact.
      for (CallBase *SharedCall : SharedCalls) {
        if (!collectStringSetFromCallArgs(SharedCall, Analysis, Names)) {
          KnownNames = false;
          break;
        }
      }
      if (!KnownNames || Names.empty())
        continue;

      SmallVector<CallBase *, 2> GenericLoads;
      SmallPtrSet<CallBase *, 4> SeenLoads;
      SmallPtrSet<Value *, 16> SeenValues;
      collectSRetReflectMethodCheckedLoads(SRetStorage, GenericTypeID,
                                           SeenValues, SeenLoads, GenericLoads);
      for (CallBase *GenericLoad : GenericLoads) {
        insertMethodNameChecks(GenericLoad, Names, Prefix);
        if (!eraseGenericCheckedLoad(GenericLoad))
          report_fatal_error(
              "llgo-lto-plugin: failed to erase generic MethodByName check");
        Changed = true;
      }

      if (!GenericLoads.empty() && std::getenv("LLGO_LTO_PLUGIN_VERBOSE")) {
        errs() << "llgo-lto-plugin: refined " << Kind << " to";
        for (const std::string &Name : Names)
          errs() << " " << Name;
        errs() << "\n";
      }
    }

    return Changed ? PreservedAnalyses::none() : PreservedAnalyses::all();
  }
};

} // namespace

namespace llgo {

void addLLGOReflectMethodByNamePass(ModulePassManager &MPM) {
  MPM.addPass(LLGOLTOPreGlobalDCEPass());
}

} // namespace llgo
