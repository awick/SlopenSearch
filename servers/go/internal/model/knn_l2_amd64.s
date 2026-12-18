//go:build !purego

#include "textflag.h"

TEXT ·l2SumF32(SB), NOSPLIT, $0-52
	MOVQ q_base+0(FP), AX
	MOVQ v_base+24(FP), CX
	MOVQ v_len+32(FP), DX
	XORPS X0, X0
	TESTQ DX, DX
	JE reduce
loop:
	MOVUPS (AX), X1
	MOVUPS (CX), X2
	SUBPS X2, X1
	MULPS X1, X1
	ADDPS X1, X0
	ADDQ $16, AX
	ADDQ $16, CX
	SUBQ $4, DX
	JNZ loop
reduce:
	// Pair the adjacent lanes, then add the two pairs in the low lane.
	MOVAPS X0, X1
	SHUFPS $0xb1, X1, X1
	ADDPS X1, X0
	MOVHLPS X0, X1
	ADDSS X1, X0
	MOVSS X0, ret+48(FP)
	RET
