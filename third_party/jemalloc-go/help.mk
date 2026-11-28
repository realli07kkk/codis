.DEFAULT_GOAL = relink

PWD := $(shell pwd)
SRC := jemalloc-5.2.1

-include $(SRC)/Makefile

# $(C_SRCS) lists src/zone.c only when the Darwin zone allocator is enabled, so
# je_zone_darwin.c must exist on Darwin and must be absent elsewhere: zone.c
# hard-errors (#error) without JEMALLOC_ZONE and cgo compiles every .c file in
# this package directory. je_zone_darwin.c is tracked, so the Codis Makefile
# (jemalloc-source-restore) puts it back once the build is finished.
relink: unlink
	@for i in $(C_SRCS); do \
		name=$$(basename $$i); \
		if [ "$$name" = "zone.c" ]; then \
			target=je_zone_darwin.c; \
		else \
			target=je_$$name; \
		fi; \
		rm -f "$$target"; \
		ln -s $(SRC)/$$i "$$target"; \
	done
	@case "$(C_SRCS)" in \
		*src/zone.c*) ;; \
		*) rm -f je_zone_darwin.c ;; \
	esac

unlink:
	@rm -f je_*.c
