package main

import "testing"

func TestPlantedFailure(t *testing.T) { t.Fatal("planted: only the Windows leg runs this") }
