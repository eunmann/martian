import martian


def main(args, outs):
    martian.log_info("HELLO running on Batch for name=%s" % args.name)
    outs.greeting = "Hello, %s!" % args.name
