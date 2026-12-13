//go:build !unix

package main

// gateChildSetup 은 유닉스 밖에서 아무것도 안 한다(출시 관문 시험 settle_gate_test.go 는 유닉스만 돈다).
func gateChildSetup() {}
