/* Prints everything PostgreSQL takes from the C library's locale: upper/lower case
 * and character classes of every code point, and the sort order of every code point
 * plus pseudo-random strings. Two images whose output is identical can share a data
 * directory without rebuilding an index. Used only while building the image. */
#include <locale.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <wchar.h>
#include <wctype.h>

#define RANDOM_STRINGS 300000
#define MAX_CP 0x10FFFF

/* strxfrm keys compare like strcoll, and are computed once per string. */
struct item { char *text, *key; };

static int by_locale(const void *a, const void *b) {
  const struct item *x = a, *y = b;
  int c = strcmp(x->key, y->key);
  return c ? c : strcmp(x->text, y->text); /* PostgreSQL's own tie-break */
}

static int is_surrogate(unsigned c) { return c >= 0xD800 && c <= 0xDFFF; }

static struct item make_item(const wchar_t *w) {
  static char buf[128], key[8192];
  /* (size_t)-1 is an error, sizeof buf means no room for the terminating null. */
  if (wcstombs(buf, w, sizeof buf) >= sizeof buf || strxfrm(key, buf, sizeof key) >= sizeof key) {
    fprintf(stderr, "cannot encode a string\n");
    exit(1);
  }
  struct item it = {strdup(buf), strdup(key)};
  if (!it.text || !it.key) {
    fprintf(stderr, "out of memory\n");
    exit(1);
  }
  return it;
}

int main(void) {
  static const wchar_t common[] = L"abcABC -_./0123\u00e9\u00c9\u00f6\u00df\u00f1\u00e7\u0130\u0131";
  struct item *s = malloc((MAX_CP + RANDOM_STRINGS) * sizeof *s);
  size_t n = 0;
  unsigned c, seed = 7;

  if (!s) {
    fprintf(stderr, "out of memory\n");
    return 1;
  }
  if (!setlocale(LC_ALL, "en_US.utf8")) {
    fprintf(stderr, "en_US.utf8 is not installed\n");
    return 1;
  }
  for (c = 1; c <= MAX_CP; c++) {
    if (is_surrogate(c)) continue;
    printf("%x %x %x %d%d%d%d%d%d%d%d\n", c, (unsigned)towlower(c), (unsigned)towupper(c),
           !!iswalpha(c), !!iswalnum(c), !!iswdigit(c), !!iswspace(c),
           !!iswpunct(c), !!iswupper(c), !!iswlower(c), !!iswprint(c));
    s[n++] = make_item((wchar_t[]){c, 0});
  }
  for (int i = 0; i < RANDOM_STRINGS; i++) {
    wchar_t w[13];
    int len = 2 + rand_r(&seed) % 11;
    for (int k = 0; k < len; k++) {
      if (rand_r(&seed) % 10 < 7)
        c = common[rand_r(&seed) % (sizeof common / sizeof *common - 1)];
      else
        do c = 0x20 + rand_r(&seed) % 0x30000; while (is_surrogate(c));
      w[k] = c;
    }
    w[len] = 0;
    s[n++] = make_item(w);
  }
  qsort(s, n, sizeof *s, by_locale);
  for (size_t i = 0; i < n; i++) puts(s[i].text);
  return 0;
}
