"""Validate the actual PDF response through an independent decoder."""
import subprocess
import sys


def verify_pdf(path):
    def pages(first, last):
        return subprocess.check_output(
            ["pdftotext", "-f", str(first), "-l", str(last), path, "-"], text=True
        )
    for n in (1,2):
        if pages(n,n).strip() != f"Page {n}":
            raise ValueError(f"page {n} contents differ")
    count = sum(line.startswith("Pages:") and line.split()[-1] == "2"
                for line in subprocess.check_output(["pdfinfo",path],text=True).splitlines())
    if count != 1:
        raise ValueError("expected a two-page PDF")


if __name__ == "__main__":
    verify_pdf(sys.argv[1])
