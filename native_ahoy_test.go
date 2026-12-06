package sea

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runNativeCase(t *testing.T, src, want string) {
	t.Helper()
	dir := t.TempDir()
	input := filepath.Join(dir, "main.ahoy")
	if err := os.WriteFile(input, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "prog")
	handled, err := tryNativeAhoy(input, ahoyRunConfig{Input: input, Output: out})
	if !handled {
		t.Fatal("native backend did not handle a supported program")
	}
	if err != nil {
		t.Fatalf("native build: %v", err)
	}
	data, err := exec.Command(out).CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, data)
	}
	if strings.TrimRight(string(data), "\r\n") != strings.TrimRight(want, "\r\n") {
		t.Fatalf("output = %q, want %q", data, want)
	}
}

func TestNativeAhoySubset(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{
			name: "print arithmetic",
			src: `@ main || do
	x: 2
	y: 3
	print("sum", x + y)
$
`,
			want: "sum 5\n",
		},
		{
			name: "loop and call",
			src: `@ sum_to |n:int| int do
	s: 0
	i: 1
	loop while i <= n do
		s = s + i
		i = i + 1
	$
	return s
$
@ main || do
	t: sum_to(10)
	print("sum", t)
$
`,
			want: "sum 55\n",
		},
		{
			name: "float bool if",
			src: `@ half |x:float| float do
	return x / 2.0
$
@ main || do
	y: half(5.0)
	b: true
	if b then
		print("half", y)
	$
$
`,
			want: "half 2.5\n",
		},
		{
			name: "string returns",
			src: `@ classify |n:int| string do
	if n < 0 then
		return "neg"
	else
		return "pos"
	$
	return "?"
$
@ main || do
	a: classify(-1)
	b: classify(2)
	print(a, b)
$
`,
			want: "neg pos\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { runNativeCase(t, tc.src, tc.want) })
	}
}

func TestNativeAhoyFallbackOnUnsupported(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "main.ahoy")
	src := `@ main || do
	a: [1, 2, 3]
	print(a)
$
`
	if err := os.WriteFile(input, []byte(src), 0644); err != nil {
		t.Fatal(err)
	}
	handled, err := tryNativeAhoy(input, ahoyRunConfig{Input: input, Output: filepath.Join(dir, "p")})
	if !handled {
		t.Fatal("expected the native backend to attempt and reject arrays")
	}
	if err == nil {
		t.Fatal("expected an unsupported error for arrays")
	}
	if !strings.Contains(err.Error(), "expression type") && !strings.Contains(err.Error(), "unsupported") {
		t.Fatalf("unexpected fallback reason: %v", err)
	}
}
